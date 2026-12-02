package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func fetcherConfigDir(t *testing.T, ids ...string) (dir, vol string) {
	t.Helper()
	dir, vol = t.TempDir(), t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("mirrord.yaml", fmt.Sprintf("state_dir: %s\nvolumes: [{id: v, mount: %s, min_free: 0}]\n", filepath.Join(vol, "state"), vol))
	write("mirrors.yaml", "mirrors: []\n")
	writeOnDemand(t, dir, vol, ids...)
	write("fetcher-admin.secret", "0123456789abcdef0123456789abcdef\n")
	return dir, vol
}

func writeOnDemand(t *testing.T, dir, vol string, ids ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("mirrors:\n")
	for _, id := range ids {
		root := filepath.Join(vol, id)
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "  - {id: %s, domain: %s.example.com, enabled: true, origin: https://origin.example.com/x, root: %s}\n", id, id, root)
	}
	if err := os.WriteFile(filepath.Join(dir, "ondemand.yaml"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFetcherUsageAndStartupErrors(t *testing.T) {
	dir, _ := fetcherConfigDir(t, "od")
	badSecret := filepath.Join(t.TempDir(), "s")
	os.WriteFile(badSecret, []byte("0123456789abcdef0123456789abcdef"), 0o644)
	tests := []struct {
		name string
		args []string
		code int
		msg  string
	}{
		{"extra arg", []string{"x"}, 2, "usage"},
		{"bad flag", []string{"-nope"}, 2, ""},
		{"missing config", []string{"-config-dir", t.TempDir()}, 1, "load config"},
		{"public admin addr", []string{"-config-dir", dir, "-admin-addr", "0.0.0.0:8302"}, 2, "not a loopback"},
		{"missing secret", []string{"-config-dir", dir, "-admin-secret-file", filepath.Join(dir, "none")}, 1, "admin secret"},
		{"readable secret", []string{"-config-dir", dir, "-admin-secret-file", badSecret}, 1, "want 0600"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out syncBuf
			if got := runFetcher(tc.args, &out); got != tc.code {
				t.Fatalf("exit %d, want %d: %s", got, tc.code, out.String())
			}
			if !strings.Contains(out.String(), tc.msg) {
				t.Fatalf("output %q lacks %q", out.String(), tc.msg)
			}
		})
	}
}

func TestFetcherRunReloadShutdown(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	dir, vol := fetcherConfigDir(t, "od")
	var out syncBuf
	done := make(chan int, 1)
	go func() {
		done <- runFetcher([]string{"-config-dir", dir, "-addr", "127.0.0.1:0", "-admin-addr", "127.0.0.1:0"}, &out)
	}()
	var addrs []string
	deadline := time.Now().Add(5 * time.Second)
	for len(addrs) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("fetcher did not start: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
		addrs = addrs[:0]
		for _, line := range strings.Split(out.String(), "\n") {
			var rec struct{ Msg, Addr string }
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == "listening" {
				addrs = append(addrs, rec.Addr)
			}
		}
	}
	status := func(mirror string) int {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addrs[0]+"/a/../b", nil)
		req.Header.Set("X-OD-Mirror", mirror)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	waitStatus := func(mirror string, want int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if status(mirror) == want {
				return
			}
		}
		t.Fatalf("mirror %s: status %d, want %d; log: %s", mirror, status(mirror), want, out.String())
	}
	// Known mirror, invalid path → 400 without contacting any origin; unknown → 404.
	waitStatus("od", 400)
	waitStatus("od2", 404)

	writeOnDemand(t, dir, vol, "od", "od2")
	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	waitStatus("od2", 400)

	os.WriteFile(filepath.Join(dir, "ondemand.yaml"), []byte("mirrors: [{id: BAD}]\n"), 0o600)
	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	for end := time.Now().Add(5 * time.Second); !strings.Contains(out.String(), "keeping the previous config"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("invalid reload not reported: %s", out.String())
		}
	}
	waitStatus("od2", 400)

	// Admin endpoint is up and guarded.
	resp, err := http.Post("http://"+addrs[1]+"/admin/purge", "application/json", strings.NewReader(`{"mirror":"od"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("admin without secret: %d", resp.StatusCode)
	}
	// The agent's reload trigger: POST /admin/reload with the secret makes a
	// newly configured mirror known without a signal.
	writeOnDemand(t, dir, vol, "od", "od2", "od3")
	req, _ := http.NewRequest(http.MethodPost, "http://"+addrs[1]+"/admin/reload", nil)
	req.Header.Set("Authorization", "Bearer 0123456789abcdef0123456789abcdef")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || status("od3") != 400 {
		t.Fatalf("admin reload: %d, od3 %d", resp.StatusCode, status("od3"))
	}
	if _, err := os.Stat(filepath.Join(vol, "state", "ondemand", "events.log")); err != nil {
		t.Fatalf("event log not created: %v", err)
	}

	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("fetcher did not stop on SIGTERM")
	}
}

func TestVolumeRootCheck(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mounted, bare := filepath.Join(base, "mnt2"), filepath.Join(base, "mnt3")
	for _, d := range []string{mounted + "/od", bare + "/od", base + "/by-uuid"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mi := fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %s rw - ext4 /dev/sdb1 rw\n", mounted)
	if err := os.WriteFile(filepath.Join(base, "mountinfo"), []byte(mi), 0o644); err != nil {
		t.Fatal(err)
	}
	insp := &volume.Inspector{MountInfoPath: filepath.Join(base, "mountinfo"), ByUUIDDir: filepath.Join(base, "by-uuid"),
		Statfs: func(string) (volume.Space, error) { return volume.Space{Total: 1, Free: 0}, nil }}
	vols := []config.Volume{{ID: "a", Mount: mounted, MinFree: 1 << 40}, {ID: "b", Mount: bare}}
	check := volumeRootCheck(func() []config.Volume { return vols }, insp)
	tests := []struct {
		name, root string
		ok         bool
	}{
		{"mounted volume (min_free ignored)", mounted + "/od", true},
		{"bare mountpoint directory", bare + "/od", false},
		{"outside every volume", base + "/elsewhere", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := check(tc.root); (err == nil) != tc.ok {
				t.Fatalf("err %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

// TestFetcherUnixSockets: the default listeners are unix sockets — the miss
// socket 0660 (nginx via the directory's group), the admin socket 0600 —
// and the agent's purge client reaches the admin socket after checking the
// peer uid.
func TestFetcherUnixSockets(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	dir, _ := fetcherConfigDir(t, "od")
	sockDir, err := os.MkdirTemp("", "fus") // short: sun_path is 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	fsock, asock := filepath.Join(sockDir, "fetch.sock"), filepath.Join(sockDir, "admin.sock")
	// A stale socket file from a crashed fetcher is replaced.
	if ln, err := net.Listen("unix", fsock); err == nil {
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
	}
	var out syncBuf
	done := make(chan int, 1)
	go func() {
		done <- runFetcher([]string{"-config-dir", dir, "-addr", "unix:" + fsock, "-admin-addr", "unix:" + asock}, &out)
	}()
	for end := time.Now().Add(5 * time.Second); strings.Count(out.String(), `"msg":"listening"`) < 2; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("fetcher did not start: %s", out.String())
		}
	}
	if strings.Contains(out.String(), "listening on TCP") {
		t.Errorf("TCP warning for unix sockets: %s", out.String())
	}
	for p, want := range map[string]os.FileMode{fsock: 0o660, asock: 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want || fi.Mode().Type() != os.ModeSocket {
			t.Errorf("%s: %v %v, want socket %#o", p, fi.Mode(), err, want)
		}
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", fsock)
	}}, Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, "http://fetcher/a/../b", nil)
	req.Header.Set("X-OD-Mirror", "od")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("miss socket: %d", resp.StatusCode)
	}
	pc := &ondemand.PurgeClient{Addr: "unix:" + asock, SecretFile: filepath.Join(dir, fetcher.AdminSecretFileName), PeerUID: os.Getuid()}
	if n, err := pc.Reload(context.Background()); err != nil || n != 1 {
		t.Fatalf("admin reload over the socket: %d %v", n, err)
	}
	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("fetcher did not stop on SIGTERM")
	}
	for _, p := range []string{fsock, asock} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s not removed: %v", p, err)
		}
	}
}
