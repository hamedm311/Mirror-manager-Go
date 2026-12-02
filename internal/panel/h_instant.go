package panel

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// browseMaxEntries bounds one cache-browser directory listing.
const browseMaxEntries = 500

// instantRow is one instant mirror with its 24 h traffic and cache size.
type instantRow struct {
	OD            config.OnDemand
	Hits, Misses  int64
	BytesServed   int64
	FetchFail     int64
	StaleServed   int64
	Cache         store.OndemandCache
	HasCache      bool
	HitPct        float64
	HasHitPercent bool
}

func sumStats(ss []store.OndemandStats) (out store.OndemandStats) {
	for _, s := range ss {
		out.Hits += s.Hits
		out.Misses += s.Misses
		out.BytesServed += s.BytesServed
		out.FetchOK += s.FetchOK
		out.FetchFail += s.FetchFail
		out.FetchBytes += s.FetchBytes
		out.StaleServed += s.StaleServed
		out.Revalidated += s.Revalidated
		out.FetchMsSum += s.FetchMsSum
		out.FetchMsMax = max(out.FetchMsMax, s.FetchMsMax)
	}
	return out
}

func (s *Server) instantRow(r *http.Request, od config.OnDemand) (instantRow, []store.OndemandStats, error) {
	ctx := r.Context()
	row := instantRow{OD: od}
	stats, err := s.st.ListOndemandStats(ctx, od.ID, store.HourOf(s.now().Add(-23*time.Hour).Unix()))
	if err != nil {
		return row, nil, err
	}
	sum := sumStats(stats)
	row.Hits, row.Misses, row.BytesServed, row.FetchFail, row.StaleServed = sum.Hits, sum.Misses, sum.BytesServed, sum.FetchFail, sum.StaleServed
	if t := sum.Hits + sum.Misses; t > 0 {
		row.HitPct, row.HasHitPercent = float64(sum.Hits)*100/float64(t), true
	}
	c, err := s.st.GetOndemandCache(ctx, od.ID)
	switch {
	case err == nil:
		row.Cache, row.HasCache = c, true
	case !errors.Is(err, store.ErrNotFound):
		return row, nil, err
	}
	return row, stats, nil
}

func (s *Server) handleInstantList(w http.ResponseWriter, r *http.Request) {
	cfg, _ := s.cfg.get(s.now())
	rows := make([]instantRow, 0, len(cfg.OnDemand))
	for _, od := range cfg.OnDemand {
		row, _, err := s.instantRow(r, od)
		if err != nil {
			s.dbError(w, r, err)
			return
		}
		rows = append(rows, row)
	}
	s.render(w, r, http.StatusOK, instantListPage(s.newCtx(w, r, "instant"), rows))
}

func (s *Server) onDemand(w http.ResponseWriter, r *http.Request) (config.OnDemand, bool) {
	cfg, _ := s.cfg.get(s.now())
	id := chi.URLParam(r, "id")
	for _, od := range cfg.OnDemand {
		if od.ID == id && agentapi.ValidID(id) {
			return od, true
		}
	}
	s.renderError(w, r, http.StatusNotFound, "err.not_found")
	return config.OnDemand{}, false
}

type instantDetail struct {
	Row   instantRow
	Day   store.OndemandStats
	Chart []hourBar
}

func (s *Server) handleInstant(w http.ResponseWriter, r *http.Request) {
	od, ok := s.onDemand(w, r)
	if !ok {
		return
	}
	c := s.newCtx(w, r, "instant")
	row, _, err := s.instantRow(r, od)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	// Hourly chart over the last 48 h, one bar per hour (missing hours = 0).
	first := store.HourOf(s.now().Unix()) - 47*3600
	stats, err := s.st.ListOndemandStats(r.Context(), od.ID, first)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	byHour := map[int64]store.OndemandStats{}
	for _, st := range stats {
		byHour[st.Hour] = st
	}
	d := instantDetail{Row: row}
	for h := first; h <= first+47*3600; h += 3600 {
		st := byHour[h]
		d.Chart = append(d.Chart, hourBar{
			Label: c.Tf("instant.bar_label", time.Unix(h, 0).In(c.Loc).Format("01-02 15:00"), st.Hits, st.Misses),
			Hits:  st.Hits, Misses: st.Misses,
		})
		if h > first+23*3600 {
			d.Day = sumStats([]store.OndemandStats{d.Day, st})
		}
	}
	s.render(w, r, http.StatusOK, instantPage(c, d))
}

// cacheEntry is one row of the cache browser.
type cacheEntry struct {
	Name    string
	Rel     string // path relative to the root; "" = not linkable/purgeable
	Dir     bool
	Symlink bool
	Size    int64
	ModTime int64
}

type browseData struct {
	OD        config.OnDemand
	Path      string
	Crumbs    []crumb
	Entries   []cacheEntry
	Truncated bool
	File      *cacheEntry // the path is a file
	ErrKey    string
}

type crumb struct{ Name, Rel string }

func crumbsOf(p string) []crumb {
	var out []crumb
	if p == "" {
		return out
	}
	parts := strings.Split(p, "/")
	for i, name := range parts {
		out = append(out, crumb{Name: name, Rel: strings.Join(parts[:i+1], "/")})
	}
	return out
}

func childPath(dir, name string) string {
	p := name
	if dir != "" {
		p = dir + "/" + name
	}
	if !agentapi.ValidPurgePath(p) {
		return ""
	}
	return p
}

// handleInstantBrowse lists one directory of an instant mirror's cache,
// using the purge path rules and os.Root so nothing outside the root (also
// via symlinks) can be listed. At most browseMaxEntries entries are shown.
func (s *Server) handleInstantBrowse(w http.ResponseWriter, r *http.Request) {
	od, ok := s.onDemand(w, r)
	if !ok {
		return
	}
	p := strings.Trim(r.URL.Query().Get("path"), "/")
	if !agentapi.ValidPurgePath(p) {
		s.renderError(w, r, http.StatusBadRequest, "instant.bad_path")
		return
	}
	d := browseData{OD: od, Path: p, Crumbs: crumbsOf(p)}
	c := s.newCtx(w, r, "instant")
	root, err := os.OpenRoot(od.Root)
	if err != nil {
		d.ErrKey = "instant.root_missing"
		s.render(w, r, http.StatusOK, instantBrowsePage(c, d))
		return
	}
	defer root.Close()
	name := p
	if name == "" {
		name = "."
	}
	fi, err := root.Lstat(name)
	if err != nil {
		d.ErrKey = "instant.not_found"
		s.render(w, r, http.StatusNotFound, instantBrowsePage(c, d))
		return
	}
	if !fi.IsDir() {
		d.File = &cacheEntry{Name: fi.Name(), Rel: p, Size: fi.Size(), ModTime: fi.ModTime().Unix(), Symlink: fi.Mode()&fs.ModeSymlink != 0}
		s.render(w, r, http.StatusOK, instantBrowsePage(c, d))
		return
	}
	f, err := root.Open(name)
	if err != nil {
		d.ErrKey = "instant.not_found"
		s.render(w, r, http.StatusNotFound, instantBrowsePage(c, d))
		return
	}
	defer f.Close()
	// Read in chunks until one entry more than the limit is seen.
	for !d.Truncated {
		ents, err := f.ReadDir(100)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".od-tmp-") {
				continue
			}
			if len(d.Entries) >= browseMaxEntries {
				d.Truncated = true
				break
			}
			ce := cacheEntry{Name: e.Name(), Rel: childPath(p, e.Name()), Dir: e.IsDir(), Symlink: e.Type()&fs.ModeSymlink != 0}
			if info, err := e.Info(); err == nil {
				ce.Size, ce.ModTime = info.Size(), info.ModTime().Unix()
			}
			d.Entries = append(d.Entries, ce)
		}
		if err != nil || len(ents) == 0 { // io.EOF or a read error: show what we have
			break
		}
	}
	slices.SortFunc(d.Entries, func(a, b cacheEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	s.render(w, r, http.StatusOK, instantBrowsePage(c, d))
}

// handleInstantPurge purges one path, or the whole cache when all=1 and the
// operator typed the mirror's id into the confirmation field.
func (s *Server) handleInstantPurge(w http.ResponseWriter, r *http.Request) {
	od, ok := s.onDemand(w, r)
	if !ok {
		return
	}
	back := "/instant/" + od.ID
	var p string
	if r.PostFormValue("all") == "1" {
		if strings.TrimSpace(r.PostFormValue("confirm")) != od.ID {
			setFlash(w, flash{Key: "instant.confirm_mismatch"})
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
	} else {
		p = strings.Trim(r.PostFormValue("path"), "/")
		if p == "" || !agentapi.ValidPurgePath(p) {
			setFlash(w, flash{Key: "instant.bad_path"})
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
		back = "/instant/" + od.ID + "/browse?path=" + urlQueryEscape(dirOf(p))
	}
	ctx, cancel := context.WithTimeout(r.Context(), slowAgentTimeout)
	defer cancel()
	res, err := s.agent.Purge(ctx, s.caller(r), od.ID, p)
	detail := ""
	if err == nil {
		detail = itoa(res.RemovedFiles) + " / " + bytesText(res.RemovedBytes)
	}
	s.done(w, r, back, err, "flash.purged", detail)
}

func dirOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}
