package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/notify"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

func (e *env) withOnDemand() {
	e.t.Helper()
	must(e.t, os.MkdirAll(e.p("vol/od"), 0o755))
	must(e.t, os.WriteFile(e.p("etc/ondemand.yaml"), []byte(fmt.Sprintf(`mirrors:
  - id: od1
    domain: od.example.org
    enabled: true
    origin: https://origin.example.org
    root: %s/vol/od
    stale_grace: 24h
    parallel_min_mb: 2
`, e.root)), 0o644))
}

func TestFetcherDownAndRecovered(t *testing.T) {
	e := newEnv(t)
	e.withOnDemand()
	e.withTelegram(0o600)
	tg := newFakeTelegram(t)
	var failing atomic.Bool
	var probes atomic.Int32
	a := e.newAgent(func(o *Options) {
		o.Notify.TelegramBaseURL = tg.srv.URL
		o.Notify.HTTPClient = tg.srv.Client()
		o.FetcherProbeInterval = -1 // probes are driven by the test
		o.FetcherProbe = func(_ context.Context, addr string) error {
			probes.Add(1)
			if addr != config.DefaultFetcherAddr {
				return fmt.Errorf("probed %q", addr)
			}
			if failing.Load() {
				return errors.New("connection refused")
			}
			return nil
		}
	})
	ctx := context.Background()
	warning := func() string {
		st, err := a.Backend().Status(ctx, ctl)
		must(t, err)
		for _, w := range st.Warnings {
			if strings.HasPrefix(w, "fetcher_down") {
				return w
			}
		}
		return ""
	}
	count := func(kind string) int { return len(notifications(t, a, kind)) }

	failing.Store(true)
	for i := 0; i < 2; i++ {
		e.advance(time.Minute)
		a.ProbeFetcher(ctx)
	}
	if count(notify.FetcherDown) != 0 || warning() != "" {
		t.Fatal("down after 2 failures (threshold 3)")
	}
	e.advance(time.Minute)
	a.ProbeFetcher(ctx)
	if n := notifications(t, a, notify.FetcherDown); len(n) != 1 || n[0].Severity != notify.Crit || n[0].Subject != FetcherSubject {
		t.Fatalf("fetcher_down = %+v", n)
	}
	if w := warning(); !strings.Contains(w, config.DefaultFetcherAddr) || !strings.Contains(w, "connection refused") {
		t.Errorf("status warning = %q", w)
	}
	e.advance(5 * time.Minute)
	a.ProbeFetcher(ctx)
	if count(notify.FetcherDown) != 1 {
		t.Error("fetcher_down not deduplicated")
	}

	failing.Store(false)
	e.advance(time.Minute)
	a.ProbeFetcher(ctx)
	a.ProbeFetcher(ctx)
	if count(notify.FetcherRecovered) != 1 || warning() != "" {
		t.Fatalf("recovered = %d, warning %q", count(notify.FetcherRecovered), warning())
	}

	// A new outage right after the recovery is reported despite the dedup window.
	failing.Store(true)
	for i := 0; i < 3; i++ {
		e.advance(time.Minute)
		a.ProbeFetcher(ctx)
	}
	if count(notify.FetcherDown) != 2 {
		t.Errorf("second outage: %d fetcher_down", count(notify.FetcherDown))
	}
	waitFor(t, "telegram deliveries", 5*time.Second, func() bool { return len(tg.got()) == 3 })

	// Shadow mode: the old system serves the instant mirrors; no probing.
	e.writeConfig(true, "")
	_, err := a.ReloadConfig(ctx)
	must(t, err)
	before := probes.Load()
	a.ProbeFetcher(ctx)
	if probes.Load() != before || warning() != "" {
		t.Error("probed in shadow mode")
	}
}

func TestProbeFetcherHTTP(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1") // must be ignored
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("method %s", r.Method)
		}
		w.WriteHeader(http.StatusNotFound) // what the fetcher answers without X-OD-Mirror
	}))
	defer srv.Close()
	if err := ProbeFetcherHTTP(context.Background(), strings.TrimPrefix(srv.URL, "http://")); err != nil {
		t.Errorf("live fetcher: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := ln.Addr().String()
	ln.Close()
	if err := ProbeFetcherHTTP(context.Background(), addr); err == nil {
		t.Error("closed port reported alive")
	}

	// The default listener is a unix socket.
	dir, err := os.MkdirTemp("", "fpu") // short: sun_path is 108 bytes
	must(t, err)
	defer os.RemoveAll(dir)
	sock := dir + "/fetch.sock"
	uln, err := net.Listen("unix", sock)
	must(t, err)
	us := &http.Server{Handler: srv.Config.Handler}
	go us.Serve(uln)
	if err := ProbeFetcherHTTP(context.Background(), "unix:"+sock); err != nil {
		t.Errorf("live fetcher on a unix socket: %v", err)
	}
	us.Close()
	if err := ProbeFetcherHTTP(context.Background(), "unix:"+sock); err == nil {
		t.Error("closed unix socket reported alive")
	}
}

func TestVolumeRecoveredResetsDedup(t *testing.T) {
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
	count := func(kind string) int { return len(notifications(t, a, kind)) }

	a.SampleVolumes(ctx)
	if count(notify.VolumeRecovered) != 0 {
		t.Fatal("recovery without an incident")
	}
	setFree(120 << 30) // 88%: warn
	e.advance(5 * time.Minute)
	a.SampleVolumes(ctx)
	setFree(400 << 30)
	e.advance(5 * time.Minute)
	a.SampleVolumes(ctx)
	a.SampleVolumes(ctx)
	if count(notify.VolumeLow) != 1 || count(notify.VolumeRecovered) != 1 {
		t.Fatalf("low %d recovered %d", count(notify.VolumeLow), count(notify.VolumeRecovered))
	}
	// Within the dedup window, a new incident is reported again.
	setFree(120 << 30)
	e.advance(5 * time.Minute)
	a.SampleVolumes(ctx)
	if count(notify.VolumeLow) != 2 {
		t.Errorf("volume_low after recovery suppressed: %d", count(notify.VolumeLow))
	}

	// Unmounted, then mounted again: recovered.
	must(t, os.WriteFile(e.p("mountinfo"), []byte("1 0 253:0 / / rw - xfs /dev/root rw\n"), 0o644))
	setFree(400 << 30)
	e.advance(5 * time.Minute)
	a.SampleVolumes(ctx)
	must(t, os.WriteFile(e.p("mountinfo"), []byte(fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %[1]s/vol rw,relatime - ext4 %[1]s/dev/sdz1 rw\n", e.root)), 0o644))
	e.advance(5 * time.Minute)
	a.SampleVolumes(ctx)
	if count(notify.VolumeUnmounted) != 1 || count(notify.VolumeRecovered) != 2 {
		t.Errorf("unmounted %d recovered %d", count(notify.VolumeUnmounted), count(notify.VolumeRecovered))
	}
}
