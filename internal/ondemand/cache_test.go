package ondemand

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScanCache(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeTree(t, root, map[string]string{"a/x.deb": "12345", "b/y.deb": "1", "a/.od-tmp-z.part": "partial-not-counted"})
	writeTree(t, outside, map[string]string{"big": strings.Repeat("x", 1000)})
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "big"), filepath.Join(root, "filelink")); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(root, "b/y.deb"), old, old); err != nil {
		t.Fatal(err)
	}
	c, complete, err := ScanCache(context.Background(), "od", root, ScanLimits{}, nil)
	if err != nil || !complete {
		t.Fatal(err, complete)
	}
	if c.Files != 2 || c.Bytes != 6 || c.OldestMtime != old.Unix() || c.NewestMtime < old.Unix() {
		t.Fatalf("scan %+v", c)
	}
	// Entry limit: partial result, not an error.
	c, complete, err = ScanCache(context.Background(), "od", root, ScanLimits{MaxEntries: 2}, nil)
	if err != nil || complete || c.Files > 2 {
		t.Fatalf("limited: %+v %v %v", c, complete, err)
	}
	if _, _, err := ScanCache(context.Background(), "od", filepath.Join(root, "nope"), ScanLimits{}, nil); !errors.Is(err, ErrRootMissing) {
		t.Fatalf("missing root: %v", err)
	}
}

func TestScanStalest(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	base := t.TempDir()
	cfg := &config.Config{}
	for _, id := range []string{"a", "b", "c"} {
		cfg.OnDemand = append(cfg.OnDemand, config.OnDemand{ID: id, Root: filepath.Join(base, id)})
		writeTree(t, filepath.Join(base, id), map[string]string{"f": id})
	}
	if err := os.RemoveAll(filepath.Join(base, "b")); err != nil { // b's volume "unmounted"
		t.Fatal(err)
	}
	clock := time.Unix(1000, 0)
	now := func() time.Time { return clock }
	var order []string
	for range 4 {
		clock = clock.Add(time.Minute)
		id, err := ScanStalest(ctx, st, cfg, ScanLimits{}, now)
		if err != nil && !errors.Is(err, ErrRootMissing) {
			t.Fatal(err)
		}
		order = append(order, id)
	}
	if got := strings.Join(order, ","); got != "a,b,c,a" {
		t.Fatalf("scan order %s (a missing root must not starve the others)", got)
	}
	rows, _ := st.ListOndemandCache(ctx)
	if len(rows) != 3 || rows[0].Files != 1 || rows[1].Files != 0 {
		t.Fatalf("rows %+v", rows)
	}
	if id, err := ScanStalest(ctx, st, &config.Config{}, ScanLimits{}, now); id != "" || err != nil {
		t.Fatal(id, err)
	}
}

func secretFile(t *testing.T, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte("0123456789abcdef0123\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPurgeClient(t *testing.T) {
	var got fetcher.PurgeRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fetcher.PurgePath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer 0123456789abcdef0123" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		switch got.Mirror {
		case "gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown instant mirror"}`))
		case "bad":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid path"}`))
		default:
			_ = json.NewEncoder(w).Encode(fetcher.PurgeResult{Mirror: got.Mirror, Path: got.Path, RemovedFiles: 2, RemovedBytes: 20})
		}
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	c := &PurgeClient{Addr: addr, SecretFile: secretFile(t, 0o600)}
	ctx := context.Background()
	res, err := c.Purge(ctx, "pypi", "packages/a b.whl")
	if err != nil || res.RemovedFiles != 2 || got.Path != "packages/a b.whl" {
		t.Fatalf("%+v %v %+v", res, err, got)
	}
	for mirror, want := range map[string]error{"gone": ErrPurgeUnknown, "bad": ErrPurgeInvalid} {
		if _, err := c.Purge(ctx, mirror, ""); !errors.Is(err, want) {
			t.Errorf("%s: %v", mirror, err)
		}
	}
	// Loose secret file mode: refused before any request.
	if _, err := (&PurgeClient{Addr: addr, SecretFile: secretFile(t, 0o644)}).Purge(ctx, "pypi", ""); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("loose secret: %v", err)
	}
	// Wrong secret.
	wrong := filepath.Join(t.TempDir(), "s")
	_ = os.WriteFile(wrong, []byte("ffffffffffffffffffff"), 0o600)
	if _, err := (&PurgeClient{Addr: addr, SecretFile: wrong}).Purge(ctx, "pypi", ""); !errors.Is(err, ErrPurgeUnauthorized) {
		t.Fatalf("wrong secret: %v", err)
	}
	// Non-loopback address refused.
	if _, err := (&PurgeClient{Addr: "10.0.0.1:8302", SecretFile: c.SecretFile}).Purge(ctx, "pypi", ""); err == nil {
		t.Fatal("non-loopback accepted")
	}
	// Fetcher down.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	down := ln.Addr().String()
	ln.Close()
	if _, err := (&PurgeClient{Addr: down, SecretFile: c.SecretFile}).Purge(ctx, "pypi", ""); !errors.Is(err, ErrFetcherUnavailable) {
		t.Fatalf("down: %v", err)
	}
}

// TestPurgeClientUnixPeerCheck: on the admin socket the secret is sent only
// to a listener running as the expected uid (the fetch user). A process that
// took the socket's place gets no request at all.
func TestPurgeClientUnixPeerCheck(t *testing.T) {
	dir, err := os.MkdirTemp("", "pcu") // short: sun_path is 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "admin.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var auth atomic.Value
	auth.Store("")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(fetcher.ReloadResult{InstantMirrors: 3})
	})}
	go srv.Serve(ln)
	defer srv.Close()
	ctx := context.Background()
	secret := secretFile(t, 0o600)

	impostor := &PurgeClient{Addr: "unix:" + sock, SecretFile: secret, PeerUID: os.Getuid() + 1}
	if _, err := impostor.Reload(ctx); !errors.Is(err, ErrFetcherImpostor) {
		t.Fatalf("listener of another uid: %v", err)
	}
	if a := auth.Load().(string); a != "" {
		t.Fatalf("secret sent to an impostor: %q", a)
	}
	ok := &PurgeClient{Addr: "unix:" + sock, SecretFile: secret, PeerUID: os.Getuid()}
	if n, err := ok.Reload(ctx); err != nil || n != 3 || !strings.HasPrefix(auth.Load().(string), "Bearer ") {
		t.Fatalf("reload: %d %v %q", n, err, auth.Load())
	}
	// A relative or odd socket path is refused before dialing.
	if _, err := (&PurgeClient{Addr: "unix:admin.sock", SecretFile: secret}).Reload(ctx); err == nil {
		t.Fatal("relative socket accepted")
	}
}
