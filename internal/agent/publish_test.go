package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/site"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// pubMirror is a published mirror (HTTPS + rsync module) named like an
// entry of the example site.yaml.
func pubMirror(root, id string) string {
	return `  - id: ` + id + `
    name: ` + id + `
    category: debian
    volume: v1
    path: ` + root + `/vol/` + id + `
    enabled: true
    upstreams: ["rsync://up.example/` + id + `"]
    schedule: "0 0 1 1 *"
    profile: rsync-archive
    health: {kind: apt}
    publish: {https: true, rsync_module: true}
`
}

// fakeNginxRunner records nginx invocations.
type fakeNginxRunner struct {
	mu    sync.Mutex
	calls []string
	fail  bool
}

func (f *fakeNginxRunner) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(args, " "))
	if f.fail && slices.Contains(args, "-t") {
		return []byte("nginx: [emerg] test failure"), errors.New("exit status 1")
	}
	return nil, nil
}

func (f *fakeNginxRunner) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (e *env) writeOndemand(ttl string) {
	e.t.Helper()
	y := `mirrors:
  - id: od1
    domain: od1.example.com
    enabled: true
    origin: https://origin.example.com/base
    root: ` + e.root + `/vol/od1
    ttl: ` + ttl + `
    tls: {mode: none}
`
	must(e.t, os.WriteFile(e.p("etc/ondemand.yaml"), []byte(y), 0o644))
}

// publishEnv: site.yaml = the example, ubuntu published, one instant mirror.
func publishEnv(t *testing.T) (*env, *fakeNginxRunner, *[]int) {
	t.Helper()
	e := newEnv(t)
	ex, err := filepath.Abs("../../deploy/examples/site.yaml")
	must(t, err)
	b, err := os.ReadFile(ex)
	must(t, err)
	must(t, os.WriteFile(e.p("etc/site.yaml"), b, 0o644))
	must(t, os.MkdirAll(e.p("vol/ubuntu"), 0o755))
	must(t, os.MkdirAll(e.p("vol/od1"), 0o755))
	e.extraGlobal = "site_url: https://mirror.example.com\nrsync_url: rsync://mirror.example.com/\n"
	e.rsyncdOn = true
	e.writeConfig(false, pubMirror(e.root, "ubuntu"))
	e.writeOndemand("0s")
	must(t, os.WriteFile(e.p("rsyncd.pid"), []byte("4242\n"), 0o644))
	return e, &fakeNginxRunner{}, &[]int{}
}

func publishOpts(nr *fakeNginxRunner, hups *[]int, mu *sync.Mutex) func(*Options) {
	return func(o *Options) {
		o.NginxRunner = nr.run
		o.NginxArgs = []string{"-p", "/test"}
		o.RsyncdSignal = func(pid int) error { mu.Lock(); *hups = append(*hups, pid); mu.Unlock(); return nil }
		o.SiteSigner = func(context.Context, string, string, string) error { return nil }
	}
}

// fakeFetcherAdmin is a fetcher admin endpoint that counts authenticated
// POST /admin/reload calls.
func fakeFetcherAdmin(t *testing.T, e *env) (opt func(*Options), reloads *atomic.Int64, srv *httptest.Server) {
	t.Helper()
	secret := e.p("etc/fetcher-admin.secret")
	must(t, os.WriteFile(secret, []byte("0123456789abcdef0123"), 0o600))
	reloads = &atomic.Int64{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fetcher.ReloadPath || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer 0123456789abcdef0123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		reloads.Add(1)
		_ = json.NewEncoder(w).Encode(fetcher.ReloadResult{InstantMirrors: 1})
	}))
	t.Cleanup(srv.Close)
	return func(o *Options) {
		o.FetcherAdminAddr = strings.TrimPrefix(srv.URL, "http://")
		o.FetcherAdminSecret = secret
	}, reloads, srv
}

func TestPublishAtStartAndReload(t *testing.T) {
	e, nr, hups := publishEnv(t)
	var mu sync.Mutex
	fopt, reloads, _ := fakeFetcherAdmin(t, e)
	a := e.newAgent(publishOpts(nr, hups, &mu), fopt)
	start(t, a)

	www := e.p("www")
	waitFor(t, "site build at start", 10*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(www, "en/about/ubuntu/index.html"))
		return err == nil
	})
	if tgt, _ := os.Readlink(filepath.Join(www, "ubuntu")); tgt != e.p("vol/ubuntu") {
		t.Errorf("webroot symlink → %q", tgt)
	}
	rs, err := os.ReadFile(e.p("rsyncd.d/mirrord.conf"))
	must(t, err)
	if !strings.Contains(string(rs), "[ubuntu]\n    path = "+e.p("vol/ubuntu")+"/\n") {
		t.Fatalf("rsyncd file:\n%s", rs)
	}
	mu.Lock()
	if !slices.Equal(*hups, []int{4242}) {
		t.Errorf("hups %v", *hups)
	}
	mu.Unlock()
	vh, err := os.ReadFile(e.p("nginx/ondemand-od1.conf"))
	must(t, err)
	if !strings.Contains(string(vh), "try_files $uri @miss;") || !strings.Contains(string(vh), "access_log "+e.p("nginx-logs")+"/od1.log od_hitmiss;") {
		t.Fatalf("vhost:\n%s", vh)
	}
	if got := strings.Join(nr.calls, "|"); got != "-p /test -t -q|-p /test -s reload" {
		t.Fatalf("nginx calls %q", got)
	}

	// Reload with changes: rsyncd regenerated + HUP, vhost switched to ttl mode.
	e.writeConfig(false, pubMirror(e.root, "ubuntu")+pubMirror(e.root, "debian"))
	e.writeOndemand("1h")
	res, err := a.ReloadConfig(context.Background())
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("reload: %+v %v", res, err)
	}
	rs, _ = os.ReadFile(e.p("rsyncd.d/mirrord.conf"))
	vh, _ = os.ReadFile(e.p("nginx/ondemand-od1.conf"))
	mu.Lock()
	nh := len(*hups)
	mu.Unlock()
	if !strings.Contains(string(rs), "[debian]") || nh != 2 || strings.Contains(string(vh), "try_files") || nr.n() != 4 {
		t.Fatalf("after reload: hups=%d nginx=%v\n%s\n%s", nh, nr.calls, rs, vh)
	}
	if reloads.Load() != 1 {
		t.Fatalf("fetcher reloads %d after an instant-mirror change, want 1", reloads.Load())
	}
	// Unchanged reload: no HUP, no nginx run.
	if _, err := a.ReloadConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	nh = len(*hups)
	mu.Unlock()
	if nh != 2 || nr.n() != 4 || reloads.Load() != 1 {
		t.Fatalf("unchanged reload: hups=%d nginx=%d fetcher=%d", nh, nr.n(), reloads.Load())
	}

	// nginx -t rejects: reload still succeeds (config is valid), the vhost
	// is rolled back, and the problem is a warning in the result and status.
	nr.mu.Lock()
	nr.fail = true
	nr.mu.Unlock()
	e.writeOndemand("0s") // back to classic: the vhost changes
	res, err = a.ReloadConfig(context.Background())
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "nginx -t") {
		t.Fatalf("reload with nginx failure: %+v %v", res, err)
	}
	if now, _ := os.ReadFile(e.p("nginx/ondemand-od1.conf")); string(now) != string(vh) {
		t.Fatal("vhost not rolled back")
	}
	st, err := a.Backend().Status(context.Background(), ctl)
	must(t, err)
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "nginx: ") }) {
		t.Fatalf("status warnings %v", st.Warnings)
	}
	nr.mu.Lock()
	nr.fail = false
	nr.mu.Unlock()
	if _, err := a.ReloadConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _ = a.Backend().Status(context.Background(), ctl)
	if slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "nginx: ") }) {
		t.Fatalf("warning not cleared: %v", st.Warnings)
	}
}

// A failed fetcher reload is a warning of the reload and a status problem
// until the next successful one.
func TestFetcherReloadFailureIsReported(t *testing.T) {
	e, nr, hups := publishEnv(t)
	var mu sync.Mutex
	fopt, reloads, srv := fakeFetcherAdmin(t, e)
	a := e.newAgent(publishOpts(nr, hups, &mu), fopt)
	start(t, a)
	srv.Close() // fetcher down
	e.writeOndemand("1h")
	res, err := a.ReloadConfig(context.Background())
	if err != nil || len(res.Warnings) != 1 || !strings.HasPrefix(res.Warnings[0], "fetcher: ") {
		t.Fatalf("reload: %+v %v", res, err)
	}
	st, err := a.Backend().Status(context.Background(), ctl)
	must(t, err)
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "fetcher: ") }) {
		t.Fatalf("status warnings %v", st.Warnings)
	}
	if reloads.Load() != 0 {
		t.Fatal("closed server counted a reload")
	}
}

func TestShadowModeGeneratesNothing(t *testing.T) {
	e, nr, hups := publishEnv(t)
	e.writeConfig(true, pubMirror(e.root, "ubuntu"))
	var mu sync.Mutex
	a := e.newAgent(publishOpts(nr, hups, &mu))
	start(t, a)
	time.Sleep(300 * time.Millisecond)
	if _, err := a.ReloadConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	for _, p := range []string{"rsyncd.d/mirrord.conf", "nginx/ondemand-od1.conf", "www/index.html", "www/ubuntu"} {
		if _, err := os.Lstat(e.p(p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s written in shadow mode", p)
		}
	}
	if nr.n() != 0 {
		t.Errorf("nginx run in shadow mode: %v", nr.calls)
	}
}

func generated(t *testing.T, www string) (int64, map[string]site.LegacyLive) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(www, "mirrors.json"))
	if err != nil {
		return 0, nil
	}
	var m site.MirrorsJSON
	must(t, json.Unmarshal(b, &m))
	return m.Generated, m.Live
}

func TestSiteBuildAfterSyncIsDebounced(t *testing.T) {
	e, nr, hups := publishEnv(t)
	var mu sync.Mutex
	a := e.newAgent(publishOpts(nr, hups, &mu), func(o *Options) { o.SiteDebounce = 1500 * time.Millisecond })
	start(t, a)
	www := e.p("www")
	waitFor(t, "first build", 10*time.Second, func() bool { g, _ := generated(t, www); return g > 0 })
	builds := func() time.Time {
		a.pub.siteMu.Lock()
		defer a.pub.siteMu.Unlock()
		return a.pub.siteLast
	}
	first := builds()

	// A successful sync triggers a rebuild that shows its result…
	rr, err := a.Backend().Run(context.Background(), ctl, "ubuntu")
	must(t, err)
	if r := waitTerminal(t, a, rr.RunID, 20*time.Second); r.State != store.StateSuccess && r.State != store.StateNoChange {
		t.Fatalf("run %s: %s", r.State, r.Error)
	}
	waitFor(t, "rebuild after the sync", 10*time.Second, func() bool {
		_, live := generated(t, www)
		return live["ubuntu"].LastSuccess != nil
	})
	second := builds()
	if d := second.Sub(first); d < 1400*time.Millisecond {
		t.Fatalf("rebuild %v after the previous one, want ≥ debounce", d)
	}
	// …and a burst of requests inside the window folds into one build.
	for range 5 {
		a.requestSite(false)
	}
	time.Sleep(2500 * time.Millisecond)
	third := builds()
	if third.Equal(second) || third.Sub(second) < 1400*time.Millisecond {
		t.Fatalf("burst: second %v third %v", second, third)
	}
	time.Sleep(300 * time.Millisecond)
	if !builds().Equal(third) {
		t.Fatal("burst produced more than one build")
	}
}

func TestPurgeThroughFetcherAdmin(t *testing.T) {
	e, nr, hups := publishEnv(t)
	must(t, os.WriteFile(e.p("vol/od1/a.deb"), []byte("12345"), 0o644))
	secret := e.p("etc/fetcher-admin.secret")
	must(t, os.WriteFile(secret, []byte("0123456789abcdef0123"), 0o600))
	var reqs []fetcher.PurgeRequest
	var rmu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer 0123456789abcdef0123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req fetcher.PurgeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		rmu.Lock()
		reqs = append(reqs, req)
		rmu.Unlock()
		if strings.Contains(req.Path, "..") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid path"}`))
			return
		}
		_ = os.Remove(e.p("vol/od1/a.deb"))
		_ = json.NewEncoder(w).Encode(fetcher.PurgeResult{Mirror: req.Mirror, Path: req.Path, RemovedFiles: 1, RemovedBytes: 5})
	}))
	defer srv.Close()
	var mu sync.Mutex
	a := e.newAgent(publishOpts(nr, hups, &mu), func(o *Options) { o.FetcherAdminAddr = strings.TrimPrefix(srv.URL, "http://") })
	start(t, a)
	b, ctx := a.Backend(), context.Background()
	caller := agentapi.Caller{Actor: "panel:alice", IP: "192.0.2.1"}

	res, err := b.Purge(ctx, caller, "od1", "a.deb")
	if err != nil || res.RemovedFiles != 1 || res.OnDemandID != "od1" || res.Path != "a.deb" {
		t.Fatalf("purge: %+v %v", res, err)
	}
	entries, _, err := a.store.ListAudit(ctx, store.AuditFilter{Action: "ondemand.purge"})
	must(t, err)
	if len(entries) != 1 || entries[0].Actor != "panel:alice" || entries[0].Target != "od1" || !strings.Contains(entries[0].Detail, "a.deb: 1 files, 5 bytes") {
		t.Fatalf("audit %+v", entries)
	}
	waitFor(t, "cache rescan after purge", 5*time.Second, func() bool {
		c, err := a.store.GetOndemandCache(ctx, "od1")
		return err == nil && c.Files == 0 && c.ScannedAt > 0
	})

	codeOf := func(err error) agentapi.Code {
		var ae *agentapi.Error
		if errors.As(err, &ae) {
			return ae.Code
		}
		return ""
	}
	if _, err := b.Purge(ctx, caller, "nope", ""); codeOf(err) != agentapi.CodeNotFound {
		t.Errorf("unknown mirror: %v", err)
	}
	if _, err := b.Purge(ctx, caller, "od1", "../x"); codeOf(err) != agentapi.CodeInvalid {
		t.Errorf("invalid path: %v", err)
	}
	// Fetcher down → unavailable, audited as a failure.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	down := ln.Addr().String()
	ln.Close()
	a.opts.FetcherAdminAddr = down
	if _, err := b.Purge(ctx, caller, "od1", ""); codeOf(err) != agentapi.CodeUnavailable {
		t.Errorf("fetcher down: %v", err)
	}
	failed, _, _ := a.store.ListAudit(ctx, store.AuditFilter{Action: "ondemand.purge_failed"})
	if len(failed) != 2 {
		t.Errorf("failed purges audited: %+v", failed)
	}
}

func TestStatsIngestAndCacheScanLoops(t *testing.T) {
	e, nr, hups := publishEnv(t)
	must(t, os.MkdirAll(e.p("nginx-logs"), 0o755))
	line := `10.0.0.1 - - [15/Nov/2026:10:20:26 +0000] "GET /a.deb HTTP/1.1" 200 100 "-" "apt" ua="%s" rt=0.001 urt="-"` + "\n"
	must(t, os.WriteFile(ondemand.AccessLogPath(e.p("nginx-logs"), "od1"),
		[]byte(strings.Replace(line, "%s", "", 1)+strings.Replace(line, "%s", "127.0.0.1:8301", 1)), 0o644))
	ev, _ := json.Marshal(fetcher.Event{TS: "2026-11-15T10:20:27.000Z", Mirror: "od1", Path: "/a.deb", Kind: fetcher.KindFetchOK, Bytes: 100, MS: 12, Status: 200})
	must(t, os.MkdirAll(e.p("state/ondemand"), 0o755))
	must(t, os.WriteFile(e.p("state/ondemand/events.log"), append(ev, '\n'), 0o644))
	must(t, os.WriteFile(e.p("vol/od1/x"), []byte("abc"), 0o644))
	var mu sync.Mutex
	a := e.newAgent(publishOpts(nr, hups, &mu), func(o *Options) {
		o.StatsInterval = 50 * time.Millisecond
		o.CacheScanInterval = 50 * time.Millisecond
	})
	start(t, a)
	ctx := context.Background()
	waitFor(t, "stats ingest", 5*time.Second, func() bool {
		rows, _ := a.store.ListOndemandStats(ctx, "od1", 0)
		return len(rows) == 1 && rows[0].Hits == 1 && rows[0].Misses == 1 && rows[0].FetchOK == 1
	})
	waitFor(t, "cache scan", 5*time.Second, func() bool {
		c, err := a.store.GetOndemandCache(ctx, "od1")
		return err == nil && c.Files == 1 && c.Bytes == 3
	})
	time.Sleep(200 * time.Millisecond) // more passes must not double-count
	rows, _ := a.store.ListOndemandStats(ctx, "od1", 0)
	if len(rows) != 1 || rows[0].Hits != 1 || rows[0].BytesServed != 200 || rows[0].FetchBytes != 100 {
		t.Fatalf("rows %+v", rows)
	}
}
