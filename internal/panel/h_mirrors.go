package panel

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// healthStates in display order.
var healthStates = []string{store.HealthHealthy, store.HealthLagging, store.HealthStale, store.HealthBroken, store.HealthUnknown}

// mirrorCard is one mirror on the dashboard and in the mirrors list.
type mirrorCard struct {
	ID, Name, Category, Volume string
	Health, Detail             string
	LastSuccess, LastAttempt   int64
	LastCheck                  int64
	Failures                   int
	Paused, Enabled            bool
	Active                     string // queued|running|""
	ActiveRunID                int64
	SizeBytes                  *int64
}

// mirrorCards joins the configured mirrors with their DB state and active runs.
func (s *Server) mirrorCards(ctx context.Context, cfg *config.Config) ([]mirrorCard, error) {
	states, err := s.st.ListMirrorStates(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.MirrorState, len(states))
	for _, st := range states {
		byID[st.MirrorID] = st
	}
	active, err := s.st.ListActive(ctx)
	if err != nil {
		return nil, err
	}
	act := map[string]store.Run{}
	for _, r := range active {
		act[r.MirrorID] = r
	}
	out := make([]mirrorCard, 0, len(cfg.Mirrors))
	for _, m := range cfg.Mirrors {
		st, ok := byID[m.ID]
		if !ok {
			st.Health = store.HealthUnknown
		}
		c := mirrorCard{
			ID: m.ID, Name: m.Name, Category: m.Category, Volume: m.Volume, Health: st.Health, Detail: st.HealthDetail,
			LastSuccess: st.LastSuccessAt, LastAttempt: st.LastAttemptAt, LastCheck: st.LastCheckAt,
			Failures: st.ConsecutiveFailures, Paused: st.Paused, Enabled: m.Enabled, SizeBytes: st.SizeBytes,
		}
		if r, ok := act[m.ID]; ok {
			c.Active, c.ActiveRunID = r.State, r.ID
		}
		out = append(out, c)
	}
	return out, nil
}

// mirrorFilter is the mirrors list's query.
type mirrorFilter struct {
	Q, Health, Category, Volume, State string
}

func (f mirrorFilter) match(c mirrorCard) bool {
	if f.Q != "" {
		q := strings.ToLower(f.Q)
		if !strings.Contains(strings.ToLower(c.ID), q) && !strings.Contains(strings.ToLower(c.Name), q) {
			return false
		}
	}
	if f.Health != "" && c.Health != f.Health {
		return false
	}
	if f.Category != "" && c.Category != f.Category {
		return false
	}
	if f.Volume != "" && c.Volume != f.Volume {
		return false
	}
	switch f.State {
	case "enabled":
		return c.Enabled && !c.Paused
	case "disabled":
		return !c.Enabled
	case "paused":
		return c.Paused
	case "active":
		return c.Active != ""
	case "failing":
		return c.Failures > 0
	}
	return true
}

type mirrorsData struct {
	Filter     mirrorFilter
	Mirrors    []mirrorCard
	Total      int
	Categories []string
	Volumes    []string
}

func (s *Server) handleMirrors(w http.ResponseWriter, r *http.Request) {
	cfg, _ := s.cfg.get(s.now())
	q := r.URL.Query()
	f := mirrorFilter{
		Q: strings.TrimSpace(q.Get("q")), Health: q.Get("health"), Category: q.Get("category"),
		Volume: q.Get("volume"), State: q.Get("state"),
	}
	if len(f.Q) > 100 {
		f.Q = f.Q[:100]
	}
	cards, err := s.mirrorCards(r.Context(), cfg)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	d := mirrorsData{Filter: f, Total: len(cards)}
	for _, c := range cards {
		if !slices.Contains(d.Categories, c.Category) && c.Category != "" {
			d.Categories = append(d.Categories, c.Category)
		}
		if f.match(c) {
			d.Mirrors = append(d.Mirrors, c)
		}
	}
	slices.Sort(d.Categories)
	for _, v := range cfg.Global.Volumes {
		d.Volumes = append(d.Volumes, v.ID)
	}
	s.render(w, r, http.StatusOK, mirrorsPage(s.newCtx(w, r, "mirrors"), d))
}

// argvLine is the resolved command of one upstream.
type argvLine struct {
	Upstream string
	Argv     string
	Err      string
}

// shellJoin renders argv for display, quoting arguments that need it.
func shellJoin(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\"'\\$`*?[]{}()<>|&;#~") {
			out[i] = strconv.Quote(a)
		} else {
			out[i] = a
		}
	}
	return strings.Join(out, " ")
}

const runsPageSize = 25

type mirrorDetail struct {
	M          config.Mirror
	Card       mirrorCard
	State      store.MirrorState
	MaxAge     string
	Argv       []argvLine
	Runs       []store.Run
	Before     int64
	NextBefore int64
	Health     []store.HealthCheck
}

func (s *Server) handleMirror(w http.ResponseWriter, r *http.Request) {
	cfg, _ := s.cfg.get(s.now())
	id := chi.URLParam(r, "id")
	m, ok := cfg.MirrorByID(id)
	if !ok || !agentapi.ValidID(id) {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	ctx := r.Context()
	d := mirrorDetail{M: m, MaxAge: m.Health.MaxAge.String()}
	cards, err := s.mirrorCards(ctx, &config.Config{Global: cfg.Global, Mirrors: []config.Mirror{m}})
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	d.Card = cards[0]
	if st, err := s.st.GetMirrorState(ctx, id); err == nil {
		d.State = st
	} else if !errors.Is(err, store.ErrNotFound) {
		s.dbError(w, r, err)
		return
	}
	for _, up := range m.Upstreams {
		line := argvLine{Upstream: up}
		argv, err := m.Argv(cfg.Global, up)
		if err != nil {
			line.Err = err.Error()
		} else {
			line.Argv = shellJoin(argv)
		}
		d.Argv = append(d.Argv, line)
	}
	d.Before, _ = strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	d.Before = max(d.Before, 0)
	d.Runs, err = s.st.ListRecent(ctx, store.RunFilter{MirrorID: id, BeforeID: d.Before, Limit: runsPageSize})
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if len(d.Runs) == runsPageSize {
		d.NextBefore = d.Runs[len(d.Runs)-1].ID
	}
	if d.Health, err = s.st.ListHealthChecks(ctx, id, 30); err != nil {
		s.dbError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, mirrorPage(s.newCtx(w, r, "mirrors"), d))
}

func (s *Server) handleMirrorAction(w http.ResponseWriter, r *http.Request) {
	id, action := chi.URLParam(r, "id"), chi.URLParam(r, "action")
	cfg, _ := s.cfg.get(s.now())
	if _, ok := cfg.MirrorByID(id); !ok || !agentapi.ValidID(id) {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	ctx, cancel := agentCtx(r)
	defer cancel()
	c := s.caller(r)
	var (
		err   error
		okKey string
	)
	switch action {
	case "run":
		_, err = s.agent.Run(ctx, c, id)
		okKey = "flash.run_queued"
	case "stop":
		_, err = s.agent.Stop(ctx, c, id)
		okKey = "flash.stop_requested"
	case "pause":
		_, err = s.agent.Pause(ctx, c, id)
		okKey = "flash.paused"
	case "resume":
		_, err = s.agent.Resume(ctx, c, id)
		okKey = "flash.resumed"
	default:
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	s.done(w, r, "/mirrors/"+id, err, okKey, "")
}

// dbError logs a database read error and shows a 500 page.
func (s *Server) dbError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("panel: database read", "path", r.URL.Path, "err", err)
	s.renderError(w, r, http.StatusInternalServerError, "err.db")
}
