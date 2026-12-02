package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// panelEnv returns a config dir and a migrated DB at <state_dir>/mirrord.db.
func panelEnv(t *testing.T) (cfgDir, db string) {
	t.Helper()
	dir, vol := fetcherConfigDir(t, "od")
	db = filepath.Join(vol, "state", "mirrord.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(db, false)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	return dir, db
}

func TestPanelStartupErrors(t *testing.T) {
	dir, _ := panelEnv(t)
	tests := []struct {
		name string
		args []string
		code int
		msg  string
	}{
		{"extra arg", []string{"x"}, 2, "usage"},
		{"bad flag", []string{"-nope"}, 2, ""},
		{"missing config", []string{"-config-dir", t.TempDir()}, 1, "load config"},
		{"missing db", []string{"-config-dir", dir, "-db", filepath.Join(t.TempDir(), "none.db")}, 1, "open database"},
		{"public listen", []string{"-config-dir", dir, "-listen", "0.0.0.0:0"}, 1, "not a loopback"},
		{"listen on a regular file", []string{"-config-dir", dir, "-listen", filepath.Join(dir, "mirrord.yaml")}, 1, "not a socket"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out syncBuf
			if code := runPanel(tc.args, &out); code != tc.code || !strings.Contains(out.String(), tc.msg) {
				t.Errorf("code %d, output %s", code, out.String())
			}
		})
	}
}

func TestPanelServesOnUnixSocket(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("refuses root by design")
	}
	dir, db := panelEnv(t)
	sockDir, err := os.MkdirTemp("", "pnlc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "panel.sock")
	me, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan int, 1)
	var out syncBuf
	go func() {
		done <- runPanelCtx(ctx, []string{"-config-dir", dir, "-db", db, "-agent-socket", filepath.Join(sockDir, "none.sock"), "-listen", sock, "-proxy-user", me.Username}, &out,
			func(a string) { ready <- a })
	}()
	select {
	case <-ready:
	case code := <-done:
		t.Fatalf("exited early: %d\n%s", code, out.String())
	case <-time.After(10 * time.Second):
		t.Fatal("panel did not start")
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket: %v %v", fi, err)
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}, Timeout: 5 * time.Second}
	for path, want := range map[string]int{"/login": 200, "/static/app.css": 200, "/": 303} {
		req, _ := http.NewRequest(http.MethodGet, "http://panel"+path, nil)
		req.Header.Set("X-Real-IP", "192.0.2.4")
		resp, err := hc.Transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want || resp.Header.Get("Content-Security-Policy") == "" {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d\n%s", code, out.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("panel did not stop")
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Errorf("socket not removed: %v", err)
	}
}
