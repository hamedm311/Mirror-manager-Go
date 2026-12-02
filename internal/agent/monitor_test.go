package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/health"
	"github.com/hamedm311/Mirror-manager-Go/internal/notify"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// fakeListing answers `rsync --list-only <uri>` from a uri → mtime map.
type fakeListing struct {
	mu    sync.Mutex
	files map[string]time.Time
	calls []string
}

func (f *fakeListing) set(uri string, t time.Time) {
	f.mu.Lock()
	f.files[uri] = t
	f.mu.Unlock()
}

func (f *fakeListing) run(_ context.Context, argv, env []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	uri := argv[len(argv)-1]
	f.calls = append(f.calls, uri)
	if argv[1] != "--list-only" || !slices.Contains(env, "TZ=UTC") {
		return nil, fmt.Errorf("unexpected listing argv %q env %q", argv, env)
	}
	t, ok := f.files[uri]
	if !ok {
		return nil, fmt.Errorf("exit status 23: no such file %s", uri)
	}
	return fmt.Appendf(nil, "-rw-r--r--  1,234 %s %s\n", t.UTC().Format("2006/01/02 15:04:05"), filepath.Base(uri)), nil
}

// fakeTelegram records sendMessage texts.
type fakeTelegram struct {
	mu    sync.Mutex
	texts []string
	srv   *httptest.Server
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	f := &fakeTelegram{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.texts = append(f.texts, b.Text)
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTelegram) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.texts)
}

const botToken = "4242:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// withTelegram appends a telegram channel (token file with mode) to mirrord.yaml.
func (e *env) withTelegram(mode os.FileMode) {
	e.t.Helper()
	tok := e.p("etc/telegram.token")
	must(e.t, os.WriteFile(tok, []byte(botToken+"\n"), 0o600))
	must(e.t, os.Chmod(tok, mode))
	f, err := os.OpenFile(e.p("etc/mirrord.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	must(e.t, err)
	_, err = fmt.Fprintf(f, "notify:\n  dedup_window: 6h\n  telegram:\n    token_file: %s\n    chat_ids: [77]\n", tok)
	must(e.t, err)
	must(e.t, f.Close())
}

func notifications(t *testing.T, a *Agent, event string) []store.Notification {
	t.Helper()
	all, err := a.store.ListNotifications(context.Background(), store.NotificationFilter{Limit: 500})
	must(t, err)
	var out []store.Notification
	for _, n := range all {
		if event == "" || n.Event == event {
			out = append(out, n)
		}
	}
	return out
}

func touch(t *testing.T, p string, mt time.Time) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte("release"), 0o644))
	must(t, os.Chtimes(p, mt, mt))
}

func TestHealthAfterSyncAndTransitions(t *testing.T) {
	e := newEnv(t)
	must(t, os.MkdirAll(e.p("vol/m6"), 0o755))
	e.writeConfig(false, fmt.Sprintf(`  - id: m6
    name: Mirror m6
    category: debian
    volume: v1
    path: %s/vol/m6
    enabled: true
    upstreams: ["rsync://up6.example/m6"]
    schedule: "0 0 1 1 *"
    profile: rsync-archive
    health: {kind: apt, max_age: 6h}
`, e.root))
	e.withTelegram(0o600)
	tg := newFakeTelegram(t)
	up := &fakeListing{files: map[string]time.Time{}}
	a := e.newAgent(func(o *Options) {
		o.HealthRunner = up.run
		o.HealthStartDelay = time.Hour // only post-sync and explicit checks
		o.Notify.TelegramBaseURL = tg.srv.URL
		o.Notify.HTTPClient = tg.srv.Client()
	})
	start(t, a)
	ctx := context.Background()

	local := e.now().Add(-3 * time.Hour).Truncate(time.Second)
	touch(t, e.p("vol/m6/dists/stable/InRelease"), local)
	uri := "rsync://up6.example/m6/dists/stable/InRelease"
	up.set(uri, local)

	// A successful sync triggers a check right away.
	r, err := a.Backend().Run(ctx, ctl, "m6")
	must(t, err)
	if f := waitTerminal(t, a, r.RunID, 10*time.Second); f.State != store.StateSuccess {
		t.Fatalf("run: %+v", f)
	}
	var hc []store.HealthCheck
	waitFor(t, "post-sync health check", 10*time.Second, func() bool {
		hc, err = a.store.ListHealthChecks(ctx, "m6", 10)
		must(t, err)
		return len(hc) > 0
	})
	if hc[0].State != "healthy" || hc[0].LocalMtime != local.Unix() || hc[0].UpstreamMtime != local.Unix() {
		t.Fatalf("health check = %+v", hc[0])
	}
	st, err := a.store.GetMirrorState(ctx, "m6")
	must(t, err)
	if st.Health != "healthy" || st.LastCheckAt == 0 {
		t.Fatalf("state = %+v", st)
	}

	// Upstream moved on long ago (> max_age 6h): stale, notified once.
	up.set(uri, e.now().Add(-7*time.Hour))
	local = e.now().Add(-30 * time.Hour)
	touch(t, e.p("vol/m6/dists/stable/InRelease"), local)
	for range 2 {
		res, err := a.CheckHealth(ctx, "m6")
		must(t, err)
		if res.State != health.Stale {
			t.Fatalf("state = %s (%s)", res.State, res.Detail)
		}
	}
	if n := notifications(t, a, notify.MirrorStale); len(n) != 1 || !strings.Contains(n[0].Message, "Mirror m6") {
		t.Fatalf("stale notifications = %+v", n)
	}

	// Back in sync: recovered (once).
	up.set(uri, local)
	for range 2 {
		res, err := a.CheckHealth(ctx, "m6")
		must(t, err)
		if res.State != health.Healthy {
			t.Fatalf("state = %s (%s)", res.State, res.Detail)
		}
	}
	rec := notifications(t, a, notify.MirrorRecovered)
	if len(rec) != 1 {
		t.Fatalf("recovered notifications = %+v", rec)
	}
	var d map[string]string
	must(t, json.Unmarshal([]byte(rec[0].Delivered), &d))
	if d["telegram:77"] != "ok" {
		t.Errorf("delivered = %v", d)
	}
	texts := tg.got()
	if len(texts) != 2 || !strings.Contains(texts[0], "کهنه") || !strings.Contains(texts[1], "«Mirror m6» دوباره سالم") {
		t.Errorf("telegram texts = %q", texts)
	}

	// /v1/status exposes it.
	s, err := a.Backend().Status(ctx, ctl)
	must(t, err)
	var m6 *struct{}
	for _, h := range s.Health {
		if h.MirrorID == "m6" {
			m6 = &struct{}{}
			if h.Health != "healthy" || h.CheckedAt == 0 || h.LastSuccessAt == 0 {
				t.Errorf("status health = %+v", h)
			}
		}
	}
	if m6 == nil || len(s.Health) != 5 {
		t.Errorf("status health = %+v", s.Health)
	}
	if !slices.Equal(s.NotifyChannels, []string{"telegram:77"}) {
		t.Errorf("channels = %v", s.NotifyChannels)
	}
}

func TestHealthBrokenVolume(t *testing.T) {
	e := newEnv(t)
	up := &fakeListing{files: map[string]time.Time{}}
	a := e.newAgent(func(o *Options) { o.HealthRunner = up.run })
	// The volume disappears from the mount table.
	must(t, os.WriteFile(e.p("mountinfo"), []byte("1 0 253:0 / / rw - xfs /dev/root rw\n"), 0o644))
	res, err := a.CheckHealth(context.Background(), "m2")
	must(t, err)
	if res.State != health.Broken {
		t.Fatalf("state = %s (%s)", res.State, res.Detail)
	}
	n := notifications(t, a, notify.MirrorStale)
	if len(n) != 1 || n[0].Severity != notify.Crit || !strings.Contains(n[0].Message, "خراب") {
		t.Fatalf("notifications = %+v", n)
	}
	if len(up.calls) != 0 {
		t.Errorf("upstream listed for a broken mirror: %v", up.calls)
	}
}

func TestRunFailedNotifiedAfterFinalAttemptOnly(t *testing.T) {
	e := newEnv(t)
	must(t, os.MkdirAll(e.p("vol/m5"), 0o755))
	e.writeConfig(false, fmt.Sprintf(`  - id: m5
    name: Mirror m5
    category: debian
    volume: v1
    path: %s/vol/m5
    enabled: true
    upstreams: ["rsync://bad.example/m5"]
    schedule: "0 0 1 1 *"
    profile: rsync-archive
    health: {kind: apt}
`, e.root))
	a := e.newAgent()
	start(t, a)
	ctx := context.Background()
	r, err := a.Backend().Run(ctx, ctl, "m5")
	must(t, err)
	if f := waitTerminal(t, a, r.RunID, 10*time.Second); f.State != store.StateFailed {
		t.Fatalf("attempt 1: %+v", f)
	}
	time.Sleep(200 * time.Millisecond) // let any (wrong) notification land
	if n := notifications(t, a, notify.RunFailed); len(n) != 0 {
		t.Fatalf("notified before the final attempt: %+v", n)
	}
	retry, err := a.store.ListActive(ctx)
	must(t, err)
	if len(retry) != 1 || retry[0].Attempt != 2 {
		t.Fatalf("retry = %+v", retry)
	}
	e.advance(2 * time.Minute) // retry_backoff is 1m
	a.nudge()
	if f := waitTerminal(t, a, retry[0].ID, 10*time.Second); f.State != store.StateFailed {
		t.Fatalf("attempt 2: %+v", f)
	}
	var n []store.Notification
	waitFor(t, "run_failed notification", 5*time.Second, func() bool {
		n = notifications(t, a, notify.RunFailed)
		return len(n) > 0
	})
	if len(n) != 1 || n[0].Subject != "m5" || !strings.Contains(n[0].Message, "attempt 2") || !strings.Contains(n[0].Message, "exit 10") {
		t.Fatalf("notifications = %+v", n)
	}
}

func TestPreflightFailureNotifiesRunFailed(t *testing.T) {
	e := newEnv(t)
	must(t, os.Rename(e.p("dev/disk/by-uuid/"+testUUID), e.p("dev/disk/by-uuid/11111111-2222-3333-4444-555555555555")))
	a := e.newAgent()
	start(t, a)
	r, err := a.Backend().Run(context.Background(), ctl, "m2")
	must(t, err)
	waitTerminal(t, a, r.RunID, 5*time.Second)
	waitFor(t, "run_failed notification", 5*time.Second, func() bool {
		n := notifications(t, a, notify.RunFailed)
		return len(n) == 1 && strings.Contains(n[0].Message, "preflight")
	})
}

func TestVolumeSampling(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	space := volume.Space{Total: 1000 << 30, Free: 500 << 30}
	e.ins.Statfs = func(string) (volume.Space, error) {
		mu.Lock()
		defer mu.Unlock()
		return space, nil
	}
	setFree := func(free uint64) { mu.Lock(); space.Free = free; mu.Unlock() }
	a := e.newAgent()
	ctx := context.Background()

	a.SampleVolumes(ctx)
	v, err := a.store.GetVolume(ctx, "v1")
	must(t, err)
	if !v.Mounted || !v.OK || v.FreeBytes != 500<<30 || v.UUID != testUUID {
		t.Fatalf("volume = %+v", v)
	}
	if n := notifications(t, a, ""); len(n) != 0 {
		t.Fatalf("notifications at 50%%: %+v", n)
	}

	steps := []struct {
		free  uint64
		event string
		sev   string
		count int
	}{
		{120 << 30, notify.VolumeLow, notify.Warn, 1}, // 88% ≥ warn 85
		{110 << 30, notify.VolumeLow, notify.Warn, 1}, // same level: dedup
		{60 << 30, notify.VolumeLow, notify.Crit, 2},  // 94% ≥ crit 92: escalation
		{500 << 20, notify.VolumeLow, notify.Crit, 2}, // below min_free, still crit: dedup
	}
	for i, s := range steps {
		e.advance(5 * time.Minute)
		setFree(s.free)
		a.SampleVolumes(ctx)
		n := notifications(t, a, s.event)
		if len(n) != s.count || n[0].Severity != s.sev {
			t.Fatalf("step %d: %+v", i, n)
		}
	}
	samples, err := a.store.ListVolumeSamples(ctx, "v1", 0)
	must(t, err)
	if len(samples) != 1+len(steps) {
		t.Errorf("%d samples", len(samples))
	}

	// Unmounted: crit notification, no sample, status says so.
	must(t, os.WriteFile(e.p("mountinfo"), []byte("1 0 253:0 / / rw - xfs /dev/root rw\n"), 0o644))
	e.advance(5 * time.Minute)
	a.SampleVolumes(ctx)
	n := notifications(t, a, notify.VolumeUnmounted)
	if len(n) != 1 || n[0].Severity != notify.Crit || n[0].Subject != "v1" {
		t.Fatalf("unmounted: %+v", n)
	}
	if s2, _ := a.store.ListVolumeSamples(ctx, "v1", 0); len(s2) != len(samples) {
		t.Error("sample recorded for an unmounted volume")
	}
	st, err := a.Backend().Status(ctx, ctl)
	must(t, err)
	if len(st.Volumes) != 1 || st.Volumes[0].Mounted || st.Volumes[0].OK || st.Volumes[0].Detail == "" {
		t.Errorf("status volumes = %+v", st.Volumes)
	}
}

func TestOpenSecretDisablesChannelAndWarns(t *testing.T) {
	e := newEnv(t)
	e.withTelegram(0o644)
	a := e.newAgent()
	st, err := a.Backend().Status(context.Background(), ctl)
	must(t, err)
	if len(st.NotifyChannels) != 0 {
		t.Errorf("channels = %v", st.NotifyChannels)
	}
	found := false
	for _, w := range st.Warnings {
		found = found || strings.Contains(w, "too open")
	}
	if !found {
		t.Errorf("warnings = %q", st.Warnings)
	}
	// Fixing the mode and reloading enables the channel.
	must(t, os.Chmod(e.p("etc/telegram.token"), 0o600))
	_, err = a.ReloadConfig(context.Background())
	must(t, err)
	st, err = a.Backend().Status(context.Background(), ctl)
	must(t, err)
	if !slices.Equal(st.NotifyChannels, []string{"telegram:77"}) {
		t.Errorf("channels after reload = %v", st.NotifyChannels)
	}
}

// TestHealthLoopChecksOneMirrorAtATime runs the periodic pass and verifies
// every enabled mirror is checked, never two at once.
func TestHealthLoopChecksOneMirrorAtATime(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{"m1", "m2", "m3", "m4"} {
		touch(t, e.p("vol/"+m+"/dists/s/InRelease"), e.now().Add(-time.Hour))
	}
	var (
		mu           sync.Mutex
		active, peak int
		listed       []string
	)
	runner := func(ctx context.Context, argv, env []string) ([]byte, error) {
		mu.Lock()
		active++
		peak = max(peak, active)
		listed = append(listed, argv[len(argv)-1])
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return nil, fmt.Errorf("unreachable")
	}
	a := e.newAgent(func(o *Options) {
		o.HealthRunner = runner
		o.HealthStartDelay = 10 * time.Millisecond
	})
	start(t, a)
	ctx := context.Background()
	waitFor(t, "a full health pass", 10*time.Second, func() bool {
		states, err := a.store.ListMirrorStates(ctx)
		must(t, err)
		n := 0
		for _, s := range states {
			if s.LastCheckAt > 0 {
				n++
			}
		}
		return n == 4
	})
	mu.Lock()
	defer mu.Unlock()
	if peak != 1 || len(listed) != 4 {
		t.Errorf("peak concurrency %d, listed %v", peak, listed)
	}
	st, err := a.store.GetMirrorState(ctx, "m1")
	must(t, err)
	if st.Health != "unknown" || !strings.Contains(st.HealthDetail, "unreachable") {
		t.Errorf("m1 = %+v", st)
	}
}
