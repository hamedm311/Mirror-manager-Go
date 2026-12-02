package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/site"
)

// Defaults of the publishing jobs (Options overrides them).
const (
	// DefaultSiteDebounce is the minimum gap between two post-sync site
	// builds; syncs finishing in between are folded into one build.
	DefaultSiteDebounce = 5 * time.Minute
	// DefaultStatsInterval is the instant-mirror log ingest period.
	DefaultStatsInterval = time.Minute
	// DefaultCacheScanInterval is the instant-mirror cache scan period (one
	// mirror per cycle).
	DefaultCacheScanInterval = 5 * time.Minute
	// purgeRescanTimeout bounds the cache rescan after a purge.
	purgeRescanTimeout = 10 * time.Minute
	// fetcherReloadTimeout bounds the fetcher's config reload.
	fetcherReloadTimeout = 30 * time.Second
)

// publishState is the agent's bookkeeping of the generated artefacts.
type publishState struct {
	siteReq   chan struct{} // nudges the site loop
	siteMu    sync.Mutex
	siteForce bool      // next build ignores the debounce (reload, start)
	siteLast  time.Time // last build attempt (monotonic clock)

	probMu   sync.Mutex
	problems map[string]string // generator → last error ("" = ok)
}

func newPublishState() publishState {
	return publishState{siteReq: make(chan struct{}, 1), problems: map[string]string{}}
}

// setProblem records (or clears, msg "") the last failure of a generator for
// /v1/status warnings and logs transitions.
func (a *Agent) setProblem(gen, msg string) {
	a.pub.probMu.Lock()
	old := a.pub.problems[gen]
	if msg == "" {
		delete(a.pub.problems, gen)
	} else {
		a.pub.problems[gen] = msg
	}
	a.pub.probMu.Unlock()
	switch {
	case msg != "" && msg != old:
		a.log.Error(gen+" generation failed", "err", msg)
	case msg == "" && old != "":
		a.log.Info(gen + " generation recovered")
	}
}

// publishProblems are the current generator failures, sorted.
func (a *Agent) publishProblems() []string {
	a.pub.probMu.Lock()
	defer a.pub.probMu.Unlock()
	out := make([]string, 0, len(a.pub.problems))
	for gen, msg := range a.pub.problems {
		out = append(out, gen+": "+msg)
	}
	slices.Sort(out)
	return out
}

// ---- site ----

// requestSite asks the site loop for a build. Post-sync requests are
// debounced (at most one build per SiteDebounce); force (start, reload)
// builds as soon as the loop gets to it.
func (a *Agent) requestSite(force bool) {
	if force {
		a.pub.siteMu.Lock()
		a.pub.siteForce = true
		a.pub.siteMu.Unlock()
	}
	select {
	case a.pub.siteReq <- struct{}{}:
	default:
	}
}

// siteLoop serialises site builds: the first request after a quiet period
// builds at once, later ones are folded into one build SiteDebounce after
// the previous.
func (a *Agent) siteLoop(ctx context.Context) {
	var (
		timer   *time.Timer
		timerC  <-chan time.Time
		pending bool
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	build := func() {
		pending, timerC = false, nil
		a.pub.siteMu.Lock()
		a.pub.siteForce = false
		a.pub.siteLast = time.Now()
		a.pub.siteMu.Unlock()
		a.BuildSite(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timerC:
			build()
		case <-a.pub.siteReq:
			a.pub.siteMu.Lock()
			force, last := a.pub.siteForce, a.pub.siteLast
			a.pub.siteMu.Unlock()
			wait := a.opts.SiteDebounce - time.Since(last)
			if force || last.IsZero() || wait <= 0 {
				if timer != nil {
					timer.Stop()
				}
				build()
				continue
			}
			if !pending {
				pending = true
				if timer == nil {
					timer = time.NewTimer(wait)
				} else {
					timer.Reset(wait)
				}
				timerC = timer.C
			}
		}
	}
}

// BuildSite renders the public site now (no debounce). Nothing happens in
// shadow mode (the old system still owns the webroot) or when the site data
// file does not exist (site not configured).
func (a *Agent) BuildSite(ctx context.Context) {
	cfg := a.cfg.Load()
	if cfg.Global.Shadow {
		a.log.Debug("shadow mode: site build skipped")
		return
	}
	data, err := site.LoadData(cfg.Global.Site.DataFile)
	if errors.Is(err, fs.ErrNotExist) {
		a.log.Debug("site data file missing; public site not built", "file", cfg.Global.Site.DataFile)
		a.setProblem("site", "")
		return
	}
	if err != nil {
		a.setProblem("site", err.Error())
		return
	}
	live, err := site.LiveFromStore(ctx, a.store, cfg, a.now())
	if err != nil {
		a.setProblem("site", err.Error())
		return
	}
	start := time.Now()
	res, err := site.Build(ctx, site.Input{Config: cfg, Data: data, Live: live, Now: a.now()},
		site.Options{Signer: a.opts.SiteSigner, Logger: a.log})
	if err != nil {
		if ctx.Err() == nil {
			a.setProblem("site", err.Error())
		}
		return
	}
	a.setProblem("site", "")
	a.log.Info("site built", "written", len(res.Written), "unchanged", res.Unchanged, "symlinks", res.Symlinks,
		"warnings", len(res.Warnings), "took", time.Since(start).Round(time.Millisecond).String())
}

// ---- rsyncd and nginx (start and reload) ----

// regenerate rewrites the rsyncd module file and the instant-mirror nginx
// vhosts from the active config, and requests a site build. It runs at
// start and after every successful reload; problems are returned as
// warnings (and shown in /v1/status) — the reload itself still succeeds.
// With reloadFetcher (the instant mirrors changed) the fetcher is told to
// re-read its config first (POST /admin/reload), so a new vhost never sends
// misses to a fetcher that does not know the mirror yet.
// In shadow mode nothing is written.
func (a *Agent) regenerate(ctx context.Context, reloadFetcher bool) []string {
	cfg := a.cfg.Load()
	if cfg.Global.Shadow {
		a.log.Debug("shadow mode: rsyncd/nginx/site generation skipped")
		return nil
	}
	var warns []string
	rr, err := site.ApplyRsyncd(cfg, site.RsyncdOptions{Signal: a.opts.RsyncdSignal})
	switch {
	case err != nil:
		a.setProblem("rsyncd", err.Error())
		warns = append(warns, "rsyncd: "+err.Error())
	default:
		a.setProblem("rsyncd", "")
		if rr.Warning != "" {
			a.log.Warn(rr.Warning)
			warns = append(warns, rr.Warning)
		}
		if rr.Changed {
			a.log.Info("rsyncd module file written", "file", cfg.Global.Rsyncd.File, "reloaded", rr.Reloaded)
		}
	}
	if reloadFetcher {
		rctx, cancel := context.WithTimeout(ctx, fetcherReloadTimeout)
		n, err := a.purgeClient().Reload(rctx)
		cancel()
		if err != nil {
			msg := err.Error() + " (the fetcher still serves the previous instant-mirror config; send it SIGHUP)"
			a.setProblem("fetcher", msg)
			warns = append(warns, "fetcher: "+msg)
		} else {
			a.setProblem("fetcher", "")
			a.log.Info("fetcher reloaded", "instant_mirrors", n)
		}
	}
	nr, err := ondemand.Apply(ctx, cfg, ondemand.ApplyOptions{Run: a.opts.NginxRunner, Args: a.opts.NginxArgs, Conf: a.opts.NginxConf})
	if err != nil {
		a.setProblem("nginx", err.Error())
		warns = append(warns, "nginx: "+err.Error())
	} else {
		a.setProblem("nginx", "")
		if nr.Changed() {
			a.log.Info("instant-mirror nginx config applied", "written", nr.Written, "removed", nr.Removed)
		}
	}
	a.requestSite(true)
	return warns
}

// ---- instant-mirror statistics ----

func (a *Agent) eventsLog() string {
	if a.opts.EventsLog != "" {
		return a.opts.EventsLog
	}
	return ondemand.EventsLogPath(a.stateDir)
}

// statsLoop ingests the access logs of every instant mirror and the
// fetcher event log every StatsInterval.
func (a *Agent) statsLoop(ctx context.Context) {
	t := time.NewTicker(a.opts.StatsInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.IngestStats(ctx)
		}
	}
}

// IngestStats runs one ingest pass.
func (a *Agent) IngestStats(ctx context.Context) {
	cfg := a.cfg.Load()
	in := &ondemand.Ingester{Store: a.store}
	for _, o := range cfg.OnDemand {
		if ctx.Err() != nil {
			return
		}
		p := ondemand.AccessLogPath(cfg.Global.Nginx.LogDir, o.ID)
		if n, err := in.IngestAccess(ctx, o.ID, p); err != nil {
			a.log.Warn("instant-mirror access log ingest", "mirror", o.ID, "file", p, "err", err)
		} else if n > 0 {
			a.log.Debug("access log ingested", "mirror", o.ID, "lines", n)
		}
	}
	if len(cfg.OnDemand) == 0 {
		return
	}
	// The event log's directory is writable by the fetch user: read only a
	// file that user owns (never a symlink or a hard link to a root file).
	ev := &ondemand.Ingester{Store: a.store}
	if uid, _, err := panelLookup(cfg.Global.FetchUser); err == nil {
		ev.Owners = []uint32{uid}
	}
	if n, err := ev.IngestEvents(ctx, a.eventsLog()); err != nil {
		a.log.Warn("fetcher event log ingest", "file", a.eventsLog(), "err", err)
	} else if n > 0 {
		a.log.Debug("event log ingested", "lines", n)
	}
}

// cacheLoop scans one instant mirror's cache every CacheScanInterval.
func (a *Agent) cacheLoop(ctx context.Context) {
	t := time.NewTicker(a.opts.CacheScanInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			id, err := ondemand.ScanStalest(ctx, a.store, a.cfg.Load(), ondemand.ScanLimits{}, a.now)
			if err != nil && ctx.Err() == nil {
				a.log.Warn("instant-mirror cache scan", "mirror", id, "err", err)
			}
		}
	}
}

// ---- purge ----

func (a *Agent) purgeClient() *ondemand.PurgeClient {
	secret := a.opts.FetcherAdminSecret
	if secret == "" {
		secret = filepath.Join(a.opts.ConfigDir, fetcher.AdminSecretFileName)
	}
	// The secret goes only to a unix-socket listener running as fetch_user;
	// an unknown fetch user matches no listener (-2 is no uid).
	peer := -2
	if uid, _, err := panelLookup(a.cfg.Load().Global.FetchUser); err == nil {
		peer = int(uid)
	}
	return &ondemand.PurgeClient{Addr: a.opts.FetcherAdminAddr, SecretFile: secret, PeerUID: peer}
}

// Purge implements agentapi.Backend: the fetcher removes path ("" = the
// whole cache) under its single-flight lock; the attempt is audited and the
// mirror's cache is rescanned in the background.
func (a *backend) Purge(ctx context.Context, c agentapi.Caller, ondemandID, path string) (agentapi.PurgeResponse, error) {
	cfg := a.cfg.Load()
	idx := slices.IndexFunc(cfg.OnDemand, func(o config.OnDemand) bool { return o.ID == ondemandID })
	if idx < 0 {
		return agentapi.PurgeResponse{}, agentapi.Errorf(agentapi.CodeNotFound, "unknown instant mirror %q", ondemandID)
	}
	o := cfg.OnDemand[idx]
	what := path
	if what == "" {
		what = "(all)"
	}
	res, err := a.purgeClient().Purge(ctx, o.ID, path)
	if err != nil {
		a.audit(ctx, c, "ondemand.purge_failed", o.ID, truncate(what+": "+err.Error(), 1000))
		switch {
		case errors.Is(err, ondemand.ErrPurgeInvalid):
			return agentapi.PurgeResponse{}, agentapi.Errorf(agentapi.CodeInvalid, "%v", err)
		case errors.Is(err, ondemand.ErrPurgeUnknown):
			return agentapi.PurgeResponse{}, agentapi.Errorf(agentapi.CodeNotFound, "the fetcher does not know %q (reload it): %v", o.ID, err)
		case errors.Is(err, ondemand.ErrFetcherUnavailable), errors.Is(err, ondemand.ErrPurgeUnauthorized),
			errors.Is(err, fs.ErrNotExist), errors.Is(err, os.ErrPermission):
			return agentapi.PurgeResponse{}, agentapi.Errorf(agentapi.CodeUnavailable, "%v", err)
		}
		return agentapi.PurgeResponse{}, err
	}
	a.audit(ctx, c, "ondemand.purge", o.ID, fmt.Sprintf("%s: %d files, %d bytes", what, res.RemovedFiles, res.RemovedBytes))
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		rctx, cancel := context.WithTimeout(context.Background(), purgeRescanTimeout)
		defer cancel()
		if err := ondemand.ScanAndStore(rctx, a.store, o, ondemand.ScanLimits{}, a.now); err != nil {
			a.log.Warn("cache rescan after purge", "mirror", o.ID, "err", err)
		}
	}()
	return agentapi.PurgeResponse{OnDemandID: o.ID, Path: path, RemovedFiles: res.RemovedFiles, RemovedBytes: res.RemovedBytes}, nil
}
