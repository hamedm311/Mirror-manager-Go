package fetcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

func waitUntil(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Revalidation must ask with the origin's Last-Modified, not with our
// download time: an origin that is a mirror keeps upstream mtimes, so a new
// file there can be older than our copy's mtime.
func TestRevalidationUsesOriginValidators(t *testing.T) {
	var mu sync.Mutex
	content, lm := "v1", modTime
	var gotIMS atomic.Value
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		gotIMS.Store(r.Header.Get("If-Modified-Since"))
		mu.Lock()
		c, m := content, lm
		mu.Unlock()
		http.ServeContent(w, r, "", m, strings.NewReader(c))
	})
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) { od.TTL.Duration = time.Hour })
	probe := filepath.Join(h.root, "probe")
	writeFile(t, probe, "x")
	if err := unix.Setxattr(probe, "user.mirrord.probe", []byte("1"), 0); err != nil {
		t.Skipf("no user xattr support in %s: %v", h.root, err)
	}
	os.Remove(probe)

	wantAccel(t, h.do(http.MethodGet, "/dists/InRelease"), "/__od-static/od/dists/InRelease")
	if got := loadValidators(filepath.Join(h.root, "dists/InRelease")); got.lastModified != modTime.Format(http.TimeFormat) {
		t.Fatalf("stored validators %+v", got)
	}
	// The origin syncs a newer file whose Last-Modified is still older than
	// our download time.
	mu.Lock()
	content, lm = "v2", modTime.Add(time.Hour)
	mu.Unlock()
	setAge(t, filepath.Join(h.root, "dists/InRelease"), 2*time.Hour)
	wantAccel(t, h.do(http.MethodGet, "/dists/InRelease"), "/__od-static/od/dists/InRelease")
	if got := gotIMS.Load(); got != modTime.Format(http.TimeFormat) {
		t.Fatalf("If-Modified-Since %q, want the origin's Last-Modified %q", got, modTime.Format(http.TimeFormat))
	}
	if got := h.read("dists/InRelease"); got != "v2" {
		t.Fatalf("content %q, want v2 (stale metadata kept)", got)
	}
	// Next revalidation uses the new Last-Modified and gets a 304.
	setAge(t, filepath.Join(h.root, "dists/InRelease"), 2*time.Hour)
	wantAccel(t, h.do(http.MethodGet, "/dists/InRelease"), "/__od-static/od/dists/InRelease")
	if k := h.eventKinds(); !slices.Equal(k, []string{KindFetchOK, KindRevalidated, KindNotModified}) {
		t.Fatalf("events %v", k)
	}
}

// A close-delimited HTTP/1.x body (no Content-Length, not chunked) cannot be
// checked for truncation, so it is never stored.
func TestCloseDelimitedBodyIsNotStored(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		buf.WriteString("HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Type: application/octet-stream\r\n\r\npartial-body")
		buf.Flush()
	})
	h := newHarness(t, o, nil)
	wantStatus(t, h.do(http.MethodGet, "/pool/a.deb"), http.StatusBadGateway)
	h.assertEmptyRoot()
	if k := h.eventKinds(); !slices.Equal(k, []string{KindFetchFail}) {
		t.Fatalf("events %v", k)
	}
}

func TestUnreachableOriginOnMissIs504(t *testing.T) {
	o := newOrigin(t, nil)
	h := newHarness(t, o, nil)
	o.Close() // connection refused
	wantStatus(t, h.do(http.MethodGet, "/f"), http.StatusGatewayTimeout)
	wantStatus(t, h.do(http.MethodHead, "/g"), http.StatusGatewayTimeout)
	h.assertEmptyRoot()
}

func TestUsageScanKeepsInflightReservations(t *testing.T) {
	u := &usage{}
	r := u.reserve(0, 0)
	if !r.add(100) {
		t.Fatal("add refused")
	}
	u.setScanned(50) // a rescan while the download is running
	if u.get() != 150 {
		t.Fatalf("used %d after scan, want 150", u.get())
	}
	r.release()
	if u.get() != 50 {
		t.Fatalf("used %d after release, want 50 (counter under-counts)", u.get())
	}
	r2 := u.reserve(0, 0)
	r2.add(30)
	u.setScanned(50)
	r2.commit(0)
	if u.get() != 80 {
		t.Fatalf("used %d after commit, want 80", u.get())
	}
}

// Files deleted behind the fetcher's back free the budget at the next rescan.
func TestRescanPicksUpExternalDeletes(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/a": "1234"}, modTime))
	h := newHarness(t, o, func(od *config.OnDemand, opts *Options) {
		od.MaxCacheMB = 1
		opts.RescanInterval = 20 * time.Millisecond
	})
	wantAccel(t, h.do(http.MethodGet, "/a"), "/__od-static/od/a")
	if n := h.f.CacheBytes("od"); n != 4 {
		t.Fatalf("usage %d", n)
	}
	writeFile(t, filepath.Join(h.root, "manual/big"), strings.Repeat("x", 1000))
	waitUntil(t, "rescan of an external write", 5*time.Second, func() bool { return h.f.CacheBytes("od") == 1004 })
	if err := os.RemoveAll(filepath.Join(h.root, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(h.root, "manual")); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "rescan of an external delete", 5*time.Second, func() bool { return h.f.CacheBytes("od") == 0 })
}

// An unmounted volume (RootCheck fails) answers 503 and never downloads.
func TestRootCheckRefusesUnmountedVolume(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/a": "1234"}, modTime))
	var calls atomic.Int64
	var mounted atomic.Bool
	h := newHarness(t, o, func(_ *config.OnDemand, opts *Options) {
		opts.RootCheckTTL = time.Hour
		opts.RootCheck = func(root string) error {
			calls.Add(1)
			if !mounted.Load() {
				return errors.New("not mounted")
			}
			return nil
		}
	})
	wantStatus(t, h.do(http.MethodGet, "/a"), http.StatusServiceUnavailable)
	wantStatus(t, h.do(http.MethodGet, "/a"), http.StatusServiceUnavailable)
	if o.hits.Load() != 0 {
		t.Fatal("origin contacted with the volume unmounted")
	}
	h.assertEmptyRoot()
	if calls.Load() != 1 {
		t.Fatalf("RootCheck called %d times, want 1 (cached)", calls.Load())
	}
	mounted.Store(true)
	h.f.rootMu.Lock()
	clear(h.f.rootChk)
	h.f.rootMu.Unlock()
	wantAccel(t, h.do(http.MethodGet, "/a"), "/__od-static/od/a")
}

// A directory removed between MkdirAll and CreateTemp (concurrent failed
// download or purge-all) is recreated instead of failing the request.
func TestDirectoryRemovedBeforeTempFile(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/pool/x/a.deb": "data"}, modTime))
	h := newHarness(t, o, nil)
	var once sync.Once
	h.f.testHookBeforeTemp = func(dir string) {
		once.Do(func() {
			if err := os.Remove(dir); err != nil {
				t.Errorf("remove %s: %v", dir, err)
			}
		})
	}
	wantAccel(t, h.do(http.MethodGet, "/pool/x/a.deb"), "/__od-static/od/pool/x/a.deb")
	if got := h.read("pool/x/a.deb"); got != "data" {
		t.Fatalf("content %q", got)
	}
}

// Purge-all skips files being downloaded instead of waiting for them, and
// finishes even when the caller's context is gone.
func TestPurgeAllSkipsInflightDownloads(t *testing.T) {
	h := newHarness(t, nil, nil)
	writeFile(t, filepath.Join(h.root, "busy.iso"), "busy")
	writeFile(t, filepath.Join(h.root, "dir/idle.deb"), "idle")
	root, err := filepath.EvalSymlinks(h.root)
	if err != nil {
		t.Fatal(err)
	}
	release, err := h.f.flights.acquire(t.Context(), filepath.Join(root, "busy.iso"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	var res PurgeResult
	go func() {
		defer close(done)
		res, err = h.f.Purge(context.WithoutCancel(ctx), "od", "")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("purge-all blocked on an in-flight download")
	}
	if err != nil || res.RemovedFiles != 1 || res.SkippedFiles != 1 {
		t.Fatalf("purge-all %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(h.root, "busy.iso")); err != nil {
		t.Fatal("in-flight file removed")
	}
	if _, err := os.Stat(filepath.Join(h.root, "dir")); err == nil {
		t.Fatal("empty directory kept")
	}
}

func adminPost(t *testing.T, url, path, secret, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// The admin secret file is re-read when it changes (rotation without restart).
func TestAdminSecretRotation(t *testing.T) {
	h := newHarness(t, nil, nil)
	sf := filepath.Join(t.TempDir(), AdminSecretFileName)
	if err := os.WriteFile(sf, []byte(testSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.f.NewAdminHandler(AdminConfig{SecretFile: sf}))
	defer srv.Close()
	body := `{"mirror":"od","path":"x"}`
	if code, b := adminPost(t, srv.URL, PurgePath, testSecret, body); code != 200 {
		t.Fatalf("old secret: %d %s", code, b)
	}
	const rotated = "a-completely-new-secret-value"
	if err := os.WriteFile(sf, []byte(rotated+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _ := adminPost(t, srv.URL, PurgePath, testSecret, body); code != 401 {
		t.Fatalf("old secret after rotation: %d", code)
	}
	if code, b := adminPost(t, srv.URL, PurgePath, rotated, body); code != 200 {
		t.Fatalf("rotated secret: %d %s", code, b)
	}
	if err := os.Chmod(sf, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(sf, time.Now(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if code, _ := adminPost(t, srv.URL, PurgePath, rotated, body); code != http.StatusServiceUnavailable {
		t.Fatalf("world-readable secret: %d", code)
	}
}

// A mirror added by a config reload (POST /admin/reload from the agent) is
// served at once; the reload endpoint requires the secret.
func TestAdminReloadAddsMirror(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/a": "AAA", "/new/b": "BBB"}, modTime))
	h := newHarness(t, o, nil)
	od1 := h.f.mirror("od").cfg
	od2 := od1
	od2.ID, od2.Origin, od2.Root = "od2", o.URL+"/new", t.TempDir()
	srv := httptest.NewServer(h.f.NewAdminHandler(AdminConfig{
		Secret: []byte(testSecret),
		Reload: func() (int, error) {
			ms := []config.OnDemand{od1, od2}
			return len(ms), h.f.Reload(ms)
		},
	}))
	defer srv.Close()
	wantStatus(t, h.doMirror(http.MethodGet, "od2", "/b"), http.StatusNotFound)
	if code, _ := adminPost(t, srv.URL, ReloadPath, "wrong-secret-0123456789", ""); code != 401 {
		t.Fatalf("reload without the secret: %d", code)
	}
	code, b := adminPost(t, srv.URL, ReloadPath, testSecret, "")
	var rr ReloadResult
	if code != 200 || json.Unmarshal(b, &rr) != nil || rr.InstantMirrors != 2 {
		t.Fatalf("reload: %d %s", code, b)
	}
	wantAccel(t, h.doMirror(http.MethodGet, "od2", "/b"), "/__od-static/od2/b")
	// Without a Reload func the endpoint does not exist.
	srv2 := httptest.NewServer(h.f.AdminHandler([]byte(testSecret)))
	defer srv2.Close()
	if code, _ := adminPost(t, srv2.URL, ReloadPath, testSecret, ""); code != 404 {
		t.Fatalf("reload without handler: %d", code)
	}
}

// Directories the fetcher cannot write to (trees of the old root fetcher)
// are reported at reload.
func TestProbeWritableReportsRootOwnedTrees(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write everywhere")
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	h := newHarness(t, nil, func(_ *config.OnDemand, opts *Options) {
		opts.Logger = slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, nil))
	})
	ro := filepath.Join(h.root, "pool")
	if err := os.MkdirAll(filepath.Join(ro, "main"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	h.f.probeWritable("od", h.root)
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(buf.String(), "unwritable_dirs=1") || !strings.Contains(buf.String(), "chown") {
		t.Fatalf("log:\n%s", buf.String())
	}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
