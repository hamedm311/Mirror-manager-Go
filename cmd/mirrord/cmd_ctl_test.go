package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
)

// fakeBackend implements the calls ctl makes; the embedded nil interface
// panics on anything else.
type fakeBackend struct {
	agentapi.Backend
	mu    sync.Mutex
	calls []string
	users map[string]agentapi.CreateUserRequest
}

func (f *fakeBackend) rec(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeBackend) Status(context.Context, agentapi.Caller) (agentapi.StatusResponse, error) {
	return agentapi.StatusResponse{Version: "t", PID: 7, BootID: "b", Mirrors: 3, Queued: 1, Shadow: true,
		Running:        []agentapi.ActiveRun{{RunID: 5, MirrorID: "debian", State: "running", Trigger: "schedule", PID: 99}},
		Warnings:       []string{"fetcher_down: instant-mirror fetcher not answering on 127.0.0.1:8301"},
		NotifyChannels: []string{"telegram:77"},
		Volumes: []agentapi.VolumeStatus{
			{ID: "mnt2", Mount: "/mnt2", Mounted: true, OK: true, TotalBytes: 4 << 40, FreeBytes: 1 << 40, UsedPct: 75, CheckedAt: 1},
			{ID: "mnt3", Mount: "/mnt3", Detail: "volume is not mounted", CheckedAt: 1},
		},
		Health: []agentapi.MirrorHealth{
			{MirrorID: "debian", Health: "healthy", LastSuccessAt: 1},
			{MirrorID: "kali", Health: "stale", Detail: "upstream newer", ConsecutiveFailures: 3, Paused: true},
		}}, nil
}

func (f *fakeBackend) Run(_ context.Context, c agentapi.Caller, id string) (agentapi.RunResponse, error) {
	f.rec("run " + id + " " + c.Actor)
	if id == "busy" {
		return agentapi.RunResponse{}, agentapi.Errorf(agentapi.CodeAlreadyActive, "already active")
	}
	return agentapi.RunResponse{RunID: 1, MirrorID: id, State: "queued"}, nil
}

func (f *fakeBackend) Stop(_ context.Context, _ agentapi.Caller, id string) (agentapi.RunResponse, error) {
	f.rec("stop " + id)
	return agentapi.RunResponse{RunID: 2, MirrorID: id, State: "running", StopRequested: true}, nil
}

func (f *fakeBackend) Pause(_ context.Context, _ agentapi.Caller, id string) (agentapi.PauseResponse, error) {
	f.rec("pause " + id)
	return agentapi.PauseResponse{MirrorID: id, Paused: true}, nil
}

func (f *fakeBackend) Resume(_ context.Context, _ agentapi.Caller, id string) (agentapi.PauseResponse, error) {
	f.rec("resume " + id)
	return agentapi.PauseResponse{MirrorID: id}, nil
}

func (f *fakeBackend) Reload(context.Context, agentapi.Caller) (agentapi.ReloadResponse, error) {
	f.rec("reload")
	return agentapi.ReloadResponse{}, agentapi.Errorf(agentapi.CodeInvalid, "mirrors.yaml: bad")
}

func (f *fakeBackend) CreateUser(_ context.Context, _ agentapi.Caller, r agentapi.CreateUserRequest) (agentapi.UserInfo, error) {
	f.mu.Lock()
	f.users[r.Name] = r
	f.mu.Unlock()
	return agentapi.UserInfo{ID: 1, Name: r.Name, Role: r.Role}, nil
}

func (f *fakeBackend) SetPassword(_ context.Context, _ agentapi.Caller, name string, r agentapi.SetPasswordRequest) (agentapi.SetPasswordResponse, error) {
	f.mu.Lock()
	u := f.users[name]
	u.Password = r.Password
	f.users[name] = u
	f.mu.Unlock()
	return agentapi.SetPasswordResponse{SessionsRevoked: 2}, nil
}

func startFake(t *testing.T) (*fakeBackend, string) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ln, err := agentapi.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBackend{users: map[string]agentapi.CreateUserRequest{}}
	srv := &agentapi.Server{Backend: fb, AllowedUIDs: []uint32{uint32(os.Getuid())}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.ServeListener(ctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return fb, sock
}

func ctlRun(sock, stdin string, tty bool, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runCtl(append([]string{"-socket", sock, "-timeout", "5s"}, args...),
		ctlIO{in: strings.NewReader(stdin), inIsTTY: tty, out: &out, err: &errb})
	return code, out.String(), errb.String()
}

func TestCtlCommands(t *testing.T) {
	fb, sock := startFake(t)
	tests := []struct {
		name    string
		args    []string
		code    int
		wantOut string
		wantErr string
	}{
		{"status", []string{"status"}, 0, "SHADOW", ""},
		{"status running", []string{"status"}, 0, "run 5", ""},
		{"status notify", []string{"status"}, 0, "notify:   telegram:77\n", ""},
		{"status fetcher", []string{"status"}, 0, "WARNING: fetcher_down", ""},
		{"status volume ok", []string{"status"}, 0, "  mnt2       /mnt2                    ok               75.0% used, 1T free  (checked", ""},
		{"status volume down", []string{"status"}, 0, "  mnt3       /mnt3                    NOT MOUNTED      volume is not mounted  (checked", ""},
		{"status health", []string{"status"}, 0, "  kali                     stale    last success -, PAUSED, 3 consecutive failures: upstream newer\n", ""},
		{"status health ok", []string{"status"}, 0, "  debian                   healthy  last success 1970-01-01 00:00:01Z\n", ""},
		{"status json", []string{"-json", "status"}, 0, `"boot_id": "b"`, ""},
		{"run", []string{"run", "debian"}, 0, "mirror debian: run 1 queued", ""},
		{"run busy", []string{"run", "busy"}, 1, "", "already active"},
		{"stop", []string{"stop", "debian"}, 0, "stop requested", ""},
		{"pause", []string{"pause", "debian"}, 0, "debian: paused", ""},
		{"resume", []string{"resume", "debian"}, 0, "debian: resumed", ""},
		{"reload rejected", []string{"reload"}, 1, "", "mirrors.yaml: bad"},
		{"run bad id", []string{"run", "Bad/ID"}, 1, "", "invalid"},
		{"run no id", []string{"run"}, 2, "", "usage"},
		{"unknown", []string{"frobnicate"}, 2, "", "unknown command"},
		{"no command", nil, 2, "", "usage"},
		{"user-add no role", []string{"user-add", "bob"}, 2, "", "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := ctlRun(sock, "", false, tc.args...)
			if code != tc.code || !strings.Contains(out, tc.wantOut) || !strings.Contains(errOut, tc.wantErr) {
				t.Errorf("code %d out %q err %q", code, out, errOut)
			}
		})
	}
	if got := strings.Join(fb.calls, ","); !strings.Contains(got, "run debian ctl:") {
		t.Errorf("actor not sent: %s", got)
	}
}

func TestCtlUserPasswords(t *testing.T) {
	fb, sock := startFake(t)
	// Password from stdin.
	code, out, errOut := ctlRun(sock, "piped password 1\n", false, "user-add", "alice", "-role", "admin")
	if code != 0 || strings.Contains(out, "one-time") {
		t.Fatalf("user-add: %d %q %q", code, out, errOut)
	}
	if fb.users["alice"].Password != "piped password 1" || fb.users["alice"].Role != "admin" {
		t.Errorf("stored: %+v", fb.users["alice"])
	}
	// Terminal: generated and printed once.
	code, out, _ = ctlRun(sock, "", true, "user-add", "-role", "viewer", "bob")
	if code != 0 || !strings.Contains(out, "one-time password") {
		t.Fatalf("generated: %d %q", code, out)
	}
	pw := fb.users["bob"].Password
	if len(pw) != 20 || !strings.Contains(out, pw) {
		t.Errorf("generated password %q not printed in %q", pw, out)
	}
	// Empty stdin also generates.
	code, out, _ = ctlRun(sock, "", false, "passwd", "alice")
	if code != 0 || !strings.Contains(out, "2 session(s) revoked") || !strings.Contains(out, fb.users["alice"].Password) {
		t.Errorf("passwd: %d %q", code, out)
	}
}

func TestCtlUnavailable(t *testing.T) {
	code, _, errOut := ctlRun(filepath.Join(t.TempDir(), "none.sock"), "", false, "status")
	if code != 3 {
		t.Errorf("code %d (%s), want 3", code, errOut)
	}
}

func TestGeneratePassword(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		p := generatePassword()
		if len(p) != 20 || strings.ContainsAny(p, "0OlI1") || seen[p] {
			t.Fatalf("bad password %q", p)
		}
		seen[p] = true
	}
}

func TestCtlActor(t *testing.T) {
	t.Setenv("SUDO_USER", "ali ce")
	if a := ctlActor(); a != "ctl:ali_ce+sudo" || !agentapi.ValidActor(a) {
		t.Errorf("actor %q", a)
	}
}

func TestAgentUsage(t *testing.T) {
	var errb bytes.Buffer
	if code := runAgent([]string{"extra"}, &errb); code != 2 {
		t.Errorf("code %d", code)
	}
	errb.Reset()
	if code := runAgent([]string{"-config-dir", filepath.Join(t.TempDir(), "missing")}, &errb); code != 1 || !strings.Contains(errb.String(), "agent start failed") {
		t.Errorf("missing config: %q", errb.String())
	}
}
