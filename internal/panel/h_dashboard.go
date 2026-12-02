package panel

import (
	"context"
	"net/http"
	"time"

	"github.com/a-h/templ"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// agentStatus asks the agent for its live status; ok=false when it cannot
// be reached (the panel then works read-only from the DB).
func (s *Server) agentStatus(r *http.Request) (agentapi.StatusResponse, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	st, err := s.agent.Status(ctx, s.caller(r))
	if err != nil {
		s.log.Warn("panel: agent status", "err", err)
		return agentapi.StatusResponse{}, false
	}
	return st, true
}

// volumeView is one volume with its last sample.
type volumeView struct {
	ID, Mount, UUID  string
	Mounted, OK      bool
	Detail           string
	Total, Free      int64
	UsedPct          float64
	Warn, Crit       int
	MinFree          int64
	CheckedAt        int64
	Spark            templ.Component
	Mirrors          int
	HasSample, Known bool
}

// Level is ok|warn|crit for the usage bar.
func (v volumeView) Level() string {
	switch {
	case !v.Mounted || !v.OK || (v.Crit > 0 && v.UsedPct >= float64(v.Crit)):
		return "crit"
	case v.Warn > 0 && v.UsedPct >= float64(v.Warn):
		return "warn"
	}
	return "ok"
}

func (s *Server) volumeViews(ctx context.Context, cfg *config.Config, withSpark bool, c *Ctx) ([]volumeView, error) {
	rows, err := s.st.ListVolumes(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]store.VolumeRow{}
	for _, v := range rows {
		byID[v.ID] = v
	}
	out := make([]volumeView, 0, len(cfg.Global.Volumes))
	for _, cv := range cfg.Global.Volumes {
		v := volumeView{ID: cv.ID, Mount: cv.Mount, UUID: cv.UUID, Warn: cv.WarnPct, Crit: cv.CritPct, MinFree: int64(cv.MinFree)}
		for _, m := range cfg.Mirrors {
			if m.Volume == cv.ID {
				v.Mirrors++
			}
		}
		if row, ok := byID[cv.ID]; ok {
			v.Known = true
			v.Mounted, v.OK, v.Detail, v.CheckedAt = row.Mounted, row.OK, row.Detail, row.CheckedAt
			v.Total, v.Free = row.TotalBytes, row.FreeBytes
			if row.TotalBytes > 0 {
				v.HasSample = true
				v.UsedPct = float64(row.TotalBytes-min(row.FreeBytes, row.TotalBytes)) * 100 / float64(row.TotalBytes)
			}
		}
		if withSpark {
			samples, err := s.st.ListVolumeSamples(ctx, cv.ID, s.now().Add(-30*24*time.Hour).Unix())
			if err != nil {
				return nil, err
			}
			ps := make([]point, 0, len(samples))
			for _, x := range samples {
				if x.TotalBytes > 0 {
					ps = append(ps, point{T: x.TS, V: float64(x.TotalBytes-min(x.FreeBytes, x.TotalBytes)) * 100 / float64(x.TotalBytes)})
				}
			}
			v.Spark = sparkline(ps, c.Tf("volumes.spark_label", cv.ID))
		}
		out = append(out, v)
	}
	return out, nil
}

type dashData struct {
	Mirrors   []mirrorCard
	Counts    map[string]int
	Volumes   []volumeView
	Active    []store.Run
	Failures  []store.Run
	Notes     []store.Notification
	Agent     agentapi.StatusResponse
	AgentOK   bool
	ConfigErr string
}

func (s *Server) dashData(r *http.Request, c *Ctx) (dashData, error) {
	ctx := r.Context()
	cfg, cerr := s.cfg.get(s.now())
	d := dashData{Counts: map[string]int{}}
	if cerr != nil {
		d.ConfigErr = cerr.Error()
	}
	var err error
	if d.Mirrors, err = s.mirrorCards(ctx, cfg); err != nil {
		return d, err
	}
	for _, m := range d.Mirrors {
		d.Counts[m.Health]++
	}
	if d.Volumes, err = s.volumeViews(ctx, cfg, false, c); err != nil {
		return d, err
	}
	if d.Active, err = s.st.ListActive(ctx); err != nil {
		return d, err
	}
	if d.Failures, err = s.st.ListRecent(ctx, store.RunFilter{States: []string{store.StateFailed, store.StateInterrupted}, Limit: 8}); err != nil {
		return d, err
	}
	if d.Notes, err = s.st.ListNotifications(ctx, store.NotificationFilter{UnreadOnly: true, Limit: 8}); err != nil {
		return d, err
	}
	d.Agent, d.AgentOK = s.agentStatus(r)
	return d, nil
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	c := s.newCtx(w, r, "dashboard")
	d, err := s.dashData(r, c)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, dashboardPage(c, d))
}

func (s *Server) handleDashboardPartial(w http.ResponseWriter, r *http.Request) {
	c := s.newCtx(nil, r, "dashboard")
	d, err := s.dashData(r, c)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, dashboardBody(c, d))
}

// ---- queue & locks ----

type queueData struct {
	Active  []store.Run
	Agent   agentapi.StatusResponse
	AgentOK bool
}

func (s *Server) queueData(r *http.Request) (queueData, error) {
	var d queueData
	var err error
	if d.Active, err = s.st.ListActive(r.Context()); err != nil {
		return d, err
	}
	d.Agent, d.AgentOK = s.agentStatus(r)
	return d, nil
}

func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	d, err := s.queueData(r)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, queuePage(s.newCtx(w, r, "queue"), d))
}

func (s *Server) handleQueuePartial(w http.ResponseWriter, r *http.Request) {
	d, err := s.queueData(r)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, queueBody(s.newCtx(nil, r, "queue"), d))
}

// ---- volumes ----

func (s *Server) handleVolumes(w http.ResponseWriter, r *http.Request) {
	cfg, _ := s.cfg.get(s.now())
	c := s.newCtx(w, r, "volumes")
	vs, err := s.volumeViews(r.Context(), cfg, true, c)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, volumesPage(c, vs))
}
