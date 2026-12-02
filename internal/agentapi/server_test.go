package agentapi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var _ Backend = (*Client)(nil)

// fakeBackend records every call and returns canned results or err.
type fakeBackend struct {
	mu    sync.Mutex
	calls []string
	last  Caller
	args  []any
	err   error
	block chan struct{} // if set, Status blocks until closed
}

func (f *fakeBackend) rec(name string, c Caller, args ...any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	f.last = c
	f.args = args
	return f.err
}

func (f *fakeBackend) snapshot() ([]string, Caller, []any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...), f.last, f.args
}

func (f *fakeBackend) Status(ctx context.Context, c Caller) (StatusResponse, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
		}
	}
	return StatusResponse{Version: "test", PID: 42, Running: []ActiveRun{{RunID: 7, MirrorID: "ubuntu", State: "running"}}}, f.rec("Status", c)
}
func (f *fakeBackend) Run(_ context.Context, c Caller, id string) (RunResponse, error) {
	return RunResponse{RunID: 1, MirrorID: id, State: "queued"}, f.rec("Run", c, id)
}
func (f *fakeBackend) Stop(_ context.Context, c Caller, id string) (RunResponse, error) {
	return RunResponse{RunID: 1, MirrorID: id, State: "running", StopRequested: true}, f.rec("Stop", c, id)
}
func (f *fakeBackend) Pause(_ context.Context, c Caller, id string) (PauseResponse, error) {
	return PauseResponse{MirrorID: id, Paused: true}, f.rec("Pause", c, id)
}
func (f *fakeBackend) Resume(_ context.Context, c Caller, id string) (PauseResponse, error) {
	return PauseResponse{MirrorID: id}, f.rec("Resume", c, id)
}
func (f *fakeBackend) Reload(_ context.Context, c Caller) (ReloadResponse, error) {
	return ReloadResponse{LoadedAt: 100, Mirrors: 22, Changed: true}, f.rec("Reload", c)
}
func (f *fakeBackend) Purge(_ context.Context, c Caller, id, p string) (PurgeResponse, error) {
	return PurgeResponse{OnDemandID: id, Path: p, RemovedFiles: 3, RemovedBytes: 300}, f.rec("Purge", c, id, p)
}
func (f *fakeBackend) CreateUser(_ context.Context, c Caller, r CreateUserRequest) (UserInfo, error) {
	return UserInfo{ID: 5, Name: r.Name, Role: r.Role}, f.rec("CreateUser", c, r)
}
func (f *fakeBackend) SetPassword(_ context.Context, c Caller, name string, r SetPasswordRequest) (SetPasswordResponse, error) {
	return SetPasswordResponse{SessionsRevoked: 2}, f.rec("SetPassword", c, name, r)
}
func (f *fakeBackend) CreateSession(_ context.Context, c Caller, r CreateSessionRequest) (CreateSessionResponse, error) {
	return CreateSessionResponse{ExpiresAt: 999}, f.rec("CreateSession", c, r)
}
func (f *fakeBackend) TouchSession(_ context.Context, c Caller, h string) error {
	return f.rec("TouchSession", c, h)
}
func (f *fakeBackend) DeleteSession(_ context.Context, c Caller, h string) error {
	return f.rec("DeleteSession", c, h)
}
func (f *fakeBackend) ValidateLogin(_ context.Context, c Caller, r LoginRequest) (LoginResponse, error) {
	return LoginResponse{User: UserInfo{ID: 5, Name: r.Name, Role: RoleAdmin}}, f.rec("ValidateLogin", c, r)
}
func (f *fakeBackend) RecordLoginAttempt(_ context.Context, c Caller, r LoginAttemptRequest) error {
	return f.rec("RecordLoginAttempt", c, r)
}
func (f *fakeBackend) Audit(_ context.Context, c Caller, r AuditRequest) error {
	return f.rec("Audit", c, r)
}

// shortDir returns a temp dir with a short path (sun_path is 108 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "aapi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// startServer runs a Server on a temp socket and returns its path; the
// server is stopped (and Serve's return checked) at cleanup.
func startServer(t *testing.T, s *Server) string {
	t.Helper()
	if s.Logger == nil {
		s.Logger = quietLogger()
	}
	sock := filepath.Join(shortDir(t), "agent.sock")
	ln, err := Listen(sock)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- s.ServeListener(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errc:
			if err != nil {
				t.Errorf("ServeListener: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("ServeListener did not return after cancel")
		}
	})
	return sock
}

func newTestServer(t *testing.T, fb *fakeBackend) (string, *Client) {
	t.Helper()
	sock := startServer(t, &Server{Backend: fb, AllowedUIDs: []uint32{uint32(os.Getuid())}})
	c := NewClient(sock, WithTimeout(5*time.Second))
	t.Cleanup(c.Close)
	return sock, c
}

const hash64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestClientServerRoundTrip(t *testing.T) {
	fb := &fakeBackend{}
	_, c := newTestServer(t, fb)
	ctx := context.Background()
	who := Caller{Actor: "panel:alice", IP: "203.0.113.9", UID: 9999, PID: 1}

	tests := []struct {
		name  string
		call  func() (any, error)
		want  string
		wantA []any
		check func(t *testing.T, res any)
	}{
		{"status", func() (any, error) { return c.Status(ctx, Caller{}) }, "Status", nil,
			func(t *testing.T, res any) {
				s := res.(StatusResponse)
				if s.Version != "test" || len(s.Running) != 1 || s.Running[0].MirrorID != "ubuntu" {
					t.Errorf("status = %+v", s)
				}
			}},
		{"run", func() (any, error) { return c.Run(ctx, who, "ubuntu") }, "Run", []any{"ubuntu"},
			func(t *testing.T, res any) {
				if r := res.(RunResponse); r.State != "queued" || r.MirrorID != "ubuntu" {
					t.Errorf("run = %+v", r)
				}
			}},
		{"stop", func() (any, error) { return c.Stop(ctx, who, "debian-cd") }, "Stop", []any{"debian-cd"},
			func(t *testing.T, res any) {
				if r := res.(RunResponse); !r.StopRequested {
					t.Errorf("stop = %+v", r)
				}
			}},
		{"pause", func() (any, error) { return c.Pause(ctx, who, "arch") }, "Pause", []any{"arch"}, nil},
		{"resume", func() (any, error) { return c.Resume(ctx, who, "arch") }, "Resume", []any{"arch"}, nil},
		{"reload", func() (any, error) { return c.Reload(ctx, who) }, "Reload", nil,
			func(t *testing.T, res any) {
				if r := res.(ReloadResponse); r.Mirrors != 22 || !r.Changed {
					t.Errorf("reload = %+v", r)
				}
			}},
		{"purge all", func() (any, error) { return c.Purge(ctx, who, "pypi", "") }, "Purge", []any{"pypi", ""}, nil},
		{"purge path", func() (any, error) { return c.Purge(ctx, who, "pypi", "packages/a b/ü.whl") }, "Purge",
			[]any{"pypi", "packages/a b/ü.whl"}, nil},
		{"create user", func() (any, error) {
			return c.CreateUser(ctx, who, CreateUserRequest{Name: "bob", Role: RoleOperator, Password: "s3cret pass"})
		}, "CreateUser", []any{CreateUserRequest{Name: "bob", Role: RoleOperator, Password: "s3cret pass"}}, nil},
		{"set password", func() (any, error) {
			return c.SetPassword(ctx, who, "bob", SetPasswordRequest{Password: "new"})
		}, "SetPassword", []any{"bob", SetPasswordRequest{Password: "new"}},
			func(t *testing.T, res any) {
				if r := res.(SetPasswordResponse); r.SessionsRevoked != 2 {
					t.Errorf("set password = %+v", r)
				}
			}},
		{"create session", func() (any, error) {
			return c.CreateSession(ctx, who, CreateSessionRequest{TokenHash: hash64, UserID: 5, CSRF: "abcdefghijklmnop", IP: "::1", UserAgent: "Mozilla/5.0"})
		}, "CreateSession", []any{CreateSessionRequest{TokenHash: hash64, UserID: 5, CSRF: "abcdefghijklmnop", IP: "::1", UserAgent: "Mozilla/5.0"}}, nil},
		{"touch session", func() (any, error) { return nil, c.TouchSession(ctx, who, hash64) }, "TouchSession", []any{hash64}, nil},
		{"delete session", func() (any, error) { return nil, c.DeleteSession(ctx, who, hash64) }, "DeleteSession", []any{hash64}, nil},
		{"login", func() (any, error) {
			return c.ValidateLogin(ctx, who, LoginRequest{Name: "alice", Password: "pw", TOTP: "123456", IP: "198.51.100.1"})
		}, "ValidateLogin", []any{LoginRequest{Name: "alice", Password: "pw", TOTP: "123456", IP: "198.51.100.1"}}, nil},
		{"login attempt", func() (any, error) {
			return nil, c.RecordLoginAttempt(ctx, who, LoginAttemptRequest{IP: "198.51.100.1"})
		}, "RecordLoginAttempt", []any{LoginAttemptRequest{IP: "198.51.100.1"}}, nil},
		{"audit", func() (any, error) {
			return nil, c.Audit(ctx, who, AuditRequest{Action: "auth.login", Target: "alice", Detail: "ok\nline2"})
		}, "Audit", []any{AuditRequest{Action: "auth.login", Target: "alice", Detail: "ok\nline2"}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := tt.call()
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			calls, caller, args := fb.snapshot()
			if got := calls[len(calls)-1]; got != tt.want {
				t.Fatalf("backend method = %q, want %q", got, tt.want)
			}
			if fmt.Sprint(args) != fmt.Sprint(tt.wantA) {
				t.Errorf("args = %#v, want %#v", args, tt.wantA)
			}
			if caller.UID != uint32(os.Getuid()) || caller.PID != int32(os.Getpid()) {
				t.Errorf("caller cred = uid %d pid %d, want peer cred uid %d pid %d (client-sent UID must be ignored)",
					caller.UID, caller.PID, os.Getuid(), os.Getpid())
			}
			if tt.want != "Status" && (caller.Actor != who.Actor || caller.IP != who.IP) {
				t.Errorf("caller = %+v, want actor/ip from %+v", caller, who)
			}
			if tt.check != nil {
				tt.check(t, res)
			}
		})
	}
}

func TestValidationRejectedBeforeBackend(t *testing.T) {
	fb := &fakeBackend{}
	_, c := newTestServer(t, fb)
	ctx := context.Background()
	who := Caller{Actor: "ctl:root"}

	tests := []struct {
		name string
		call func() error
	}{
		{"missing actor", func() error { _, err := c.Run(ctx, Caller{}, "ubuntu"); return err }},
		{"bad actor", func() error { _, err := c.Run(ctx, Caller{Actor: "a b"}, "ubuntu"); return err }},
		{"bad actor on GET", func() error { _, err := c.Status(ctx, Caller{Actor: "x\ty"}); return err }},
		{"bad client ip", func() error { _, err := c.Run(ctx, Caller{Actor: "p", IP: "nope"}, "ubuntu"); return err }},
		{"bad mirror id upper", func() error { _, err := c.Run(ctx, who, "Ubuntu"); return err }},
		{"bad mirror id slash", func() error { _, err := c.Pause(ctx, who, "a/b"); return err }},
		{"bad mirror id dots", func() error { _, err := c.Stop(ctx, who, ".."); return err }},
		{"bad ondemand id", func() error { _, err := c.Purge(ctx, who, "a.b", ""); return err }},
		{"purge traversal", func() error { _, err := c.Purge(ctx, who, "pypi", "a/../../etc/passwd"); return err }},
		{"purge absolute", func() error { _, err := c.Purge(ctx, who, "pypi", "/etc/passwd"); return err }},
		{"purge root slash", func() error { _, err := c.Purge(ctx, who, "pypi", "/"); return err }},
		{"purge tmp", func() error { _, err := c.Purge(ctx, who, "pypi", "a/.od-tmp-123"); return err }},
		{"user bad name", func() error {
			_, err := c.CreateUser(ctx, who, CreateUserRequest{Name: "Root!", Role: RoleAdmin, Password: "x"})
			return err
		}},
		{"user bad role", func() error {
			_, err := c.CreateUser(ctx, who, CreateUserRequest{Name: "bob", Role: "god", Password: "x"})
			return err
		}},
		{"user empty password", func() error {
			_, err := c.CreateUser(ctx, who, CreateUserRequest{Name: "bob", Role: RoleAdmin})
			return err
		}},
		{"password NUL", func() error {
			_, err := c.SetPassword(ctx, who, "bob", SetPasswordRequest{Password: "a\x00b"})
			return err
		}},
		{"password bad user path", func() error {
			_, err := c.SetPassword(ctx, who, "../x", SetPasswordRequest{Password: "a"})
			return err
		}},
		{"session bad hash", func() error {
			_, err := c.CreateSession(ctx, who, CreateSessionRequest{TokenHash: "ABC", UserID: 1, CSRF: "abcdefghijklmnop"})
			return err
		}},
		{"session zero user", func() error {
			_, err := c.CreateSession(ctx, who, CreateSessionRequest{TokenHash: hash64, CSRF: "abcdefghijklmnop"})
			return err
		}},
		{"session short csrf", func() error {
			_, err := c.CreateSession(ctx, who, CreateSessionRequest{TokenHash: hash64, UserID: 1, CSRF: "short"})
			return err
		}},
		{"session UA newline", func() error {
			_, err := c.CreateSession(ctx, who, CreateSessionRequest{TokenHash: hash64, UserID: 1, CSRF: "abcdefghijklmnop", UserAgent: "a\nb"})
			return err
		}},
		{"delete bad hash", func() error { return c.DeleteSession(ctx, who, strings.ToUpper(hash64)) }},
		{"touch bad hash", func() error { return c.TouchSession(ctx, who, "x") }},
		{"login bad ip", func() error {
			_, err := c.ValidateLogin(ctx, who, LoginRequest{Name: "alice", Password: "pw", IP: ""})
			return err
		}},
		{"login bad totp", func() error {
			_, err := c.ValidateLogin(ctx, who, LoginRequest{Name: "alice", Password: "pw", TOTP: "12ab56", IP: "::1"})
			return err
		}},
		{"attempt bad ip", func() error { return c.RecordLoginAttempt(ctx, who, LoginAttemptRequest{IP: "1.2.3"}) }},
		{"audit bad action", func() error { return c.Audit(ctx, who, AuditRequest{Action: "Login Now"}) }},
		{"audit control detail", func() error { return c.Audit(ctx, who, AuditRequest{Action: "x", Detail: "a\x1bb"}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("err = %v, want bad_request", err)
			}
		})
	}
	if calls, _, _ := fb.snapshot(); len(calls) != 0 {
		t.Errorf("backend was called for invalid requests: %v", calls)
	}
}

func TestBackendErrorMapping(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode Code
		wantMsg  string
	}{
		{"wrapped sentinel", fmt.Errorf("mirror %q: %w", "ubuntu", ErrAlreadyActive), CodeAlreadyActive, `mirror "ubuntu"`},
		{"bare sentinel", ErrNotFound, CodeNotFound, "not_found"},
		{"errorf", Errorf(CodeInvalid, "mirrors.yaml: mirrors[3].id: bad"), CodeInvalid, "mirrors.yaml: mirrors[3].id: bad"},
		{"wrapped errorf", fmt.Errorf("reload: %w", Errorf(CodeInvalid, "bad")), CodeInvalid, "bad"},
		{"rate limited", ErrRateLimited, CodeRateLimited, "rate_limited"},
		{"plain error hidden", errors.New("open /var/lib/mirrord/secret: permission denied"), CodeInternal, "internal error"},
		{"explicit internal hidden", Errorf(CodeInternal, "db path /x"), CodeInternal, "internal error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fb := &fakeBackend{err: tt.err}
			_, c := newTestServer(t, fb)
			_, err := c.Run(context.Background(), Caller{Actor: "ctl:root"}, "ubuntu")
			var ae *Error
			if !errors.As(err, &ae) {
				t.Fatalf("err = %T %v, want *Error", err, err)
			}
			if ae.Code != tt.wantCode || ae.Message != tt.wantMsg {
				t.Errorf("got {%s %q}, want {%s %q}", ae.Code, ae.Message, tt.wantCode, tt.wantMsg)
			}
			if !errors.Is(err, &Error{Code: tt.wantCode}) {
				t.Errorf("errors.Is(err, code %s) = false", tt.wantCode)
			}
		})
	}
}

// rawRequest sends one HTTP request over the socket and returns status and body.
func rawRequest(t *testing.T, sock, method, path, ctype, body string, hdr map[string]string) (int, string) {
	t.Helper()
	c := NewClient(sock)
	defer c.Close()
	req, err := http.NewRequest(method, baseURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body == "" {
		req.Body = http.NoBody
		req.ContentLength = 0
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("response Content-Type = %q", ct)
	}
	return resp.StatusCode, string(b)
}

func TestStrictDecodingAndRouting(t *testing.T) {
	fb := &fakeBackend{}
	sock, _ := newTestServer(t, fb)
	actor := map[string]string{HeaderActor: "ctl:root"}
	const js = "application/json"

	tests := []struct {
		name, method, path, ctype, body string
		hdr                             map[string]string
		wantStatus                      int
		wantCode                        Code
	}{
		{"unknown field", "POST", "/v1/users", js, `{"name":"bob","role":"admin","password":"x","is_root":true}`, actor, 400, CodeBadRequest},
		{"trailing data", "POST", "/v1/users", js, `{"name":"bob","role":"admin","password":"x"} {}`, actor, 400, CodeBadRequest},
		{"trailing garbage", "POST", "/v1/audit", js, `{"action":"x"}x`, actor, 400, CodeBadRequest},
		{"not an object", "POST", "/v1/audit", js, `["x"]`, actor, 400, CodeBadRequest},
		{"empty body required", "POST", "/v1/users", js, ``, actor, 400, CodeBadRequest},
		{"wrong type", "POST", "/v1/sessions", js, `{"token_hash":"` + hash64 + `","user_id":"1","csrf":"abcdefghijklmnop"}`, actor, 400, CodeBadRequest},
		{"no content type", "POST", "/v1/audit", "", `{"action":"x"}`, actor, 415, CodeUnsupportedMedia},
		{"form content type", "POST", "/v1/audit", "application/x-www-form-urlencoded", `action=x`, actor, 415, CodeUnsupportedMedia},
		{"too large", "POST", "/v1/audit", js, `{"action":"x","detail":"` + strings.Repeat("a", MaxBodyBytes) + `"}`, actor, 413, CodeTooLarge},
		{"run with unknown field", "POST", "/v1/mirrors/ubuntu/run", js, `{"force":true}`, actor, 400, CodeBadRequest},
		{"run with array", "POST", "/v1/mirrors/ubuntu/run", js, `[]`, actor, 400, CodeBadRequest},
		{"unknown mirror action", "POST", "/v1/mirrors/ubuntu/explode", "", ``, actor, 404, CodeNotFound},
		{"unknown route", "GET", "/v2/status", "", ``, nil, 404, CodeNotFound},
		{"GET on mutation", "GET", "/v1/reload", "", ``, actor, 405, CodeMethodNotAllowed},
		{"POST on status", "POST", "/v1/status", "", ``, actor, 405, CodeMethodNotAllowed},
		{"server checks mirror id", "POST", "/v1/mirrors/Ubuntu/run", "", ``, actor, 400, CodeBadRequest},
		{"server checks ondemand id", "POST", "/v1/ondemand/a_b/purge", js, `{"path":""}`, actor, 400, CodeBadRequest},
		{"server checks user name", "POST", "/v1/users/ROOT/password", js, `{"password":"x"}`, actor, 400, CodeBadRequest},
		{"server checks hash", "DELETE", "/v1/sessions/xyz", "", ``, actor, 400, CodeBadRequest},
		{"purge missing body", "POST", "/v1/ondemand/pypi/purge", js, ``, actor, 400, CodeBadRequest},
		{"DELETE needs actor", "DELETE", "/v1/sessions/" + hash64, "", ``, nil, 400, CodeBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := rawRequest(t, sock, tt.method, tt.path, tt.ctype, tt.body, tt.hdr)
			if status != tt.wantStatus {
				t.Errorf("status = %d, want %d (body %s)", status, tt.wantStatus, body)
			}
			if !strings.Contains(body, `"code":"`+string(tt.wantCode)+`"`) || !strings.Contains(body, `"error":`) {
				t.Errorf("body = %s, want envelope with code %s", body, tt.wantCode)
			}
		})
	}
	if calls, _, _ := fb.snapshot(); len(calls) != 0 {
		t.Errorf("backend called: %v", calls)
	}

	// Accepted variants of an optional body.
	for _, body := range []string{"", "{}", " { } \n"} {
		ct := js
		if body == "" {
			ct = ""
		}
		if status, b := rawRequest(t, sock, "POST", "/v1/reload", ct, body, actor); status != 200 {
			t.Errorf("reload with body %q: status %d %s", body, status, b)
		}
	}
	// Parameters on the content type are fine.
	if status, b := rawRequest(t, sock, "POST", "/v1/audit", "application/json; charset=utf-8", `{"action":"x"}`, actor); status != 200 {
		t.Errorf("audit with charset: %d %s", status, b)
	}
}

func TestUnauthorisedUIDRejectedBeforeReading(t *testing.T) {
	tests := []struct {
		name string
		cred PeerCredFunc
	}{
		{"other uid", func(*net.UnixConn) (PeerCred, error) { return PeerCred{UID: 12345, PID: 1}, nil }},
		{"cred error", func(*net.UnixConn) (PeerCred, error) { return PeerCred{}, errors.New("boom") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fb := &fakeBackend{}
			var seen int
			var mu sync.Mutex
			sock := startServer(t, &Server{
				Backend:     fb,
				AllowedUIDs: []uint32{0, uint32(os.Getuid())},
				PeerCred: func(c *net.UnixConn) (PeerCred, error) {
					mu.Lock()
					seen++
					mu.Unlock()
					return tt.cred(c)
				},
			})
			c := NewClient(sock, WithTimeout(3*time.Second))
			defer c.Close()
			_, err := c.Run(context.Background(), Caller{Actor: "ctl:root"}, "ubuntu")
			if err == nil {
				t.Fatal("request from unauthorised peer succeeded")
			}
			var ae *Error
			if errors.As(err, &ae) {
				t.Fatalf("got an HTTP response (%v); connection should be closed without one", err)
			}
			// The server must have closed without reading: a raw conn sees EOF.
			conn, err := net.Dial("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := bufio.NewReader(conn).ReadByte(); err == nil {
				t.Error("server sent data to an unauthorised peer")
			}
			if calls, _, _ := fb.snapshot(); len(calls) != 0 {
				t.Errorf("backend called: %v", calls)
			}
			mu.Lock()
			defer mu.Unlock()
			if seen == 0 {
				t.Error("peer credential func never called")
			}
		})
	}
}

func TestEmptyAllowListRejectsEveryone(t *testing.T) {
	fb := &fakeBackend{}
	sock := startServer(t, &Server{Backend: fb})
	c := NewClient(sock, WithTimeout(3*time.Second))
	defer c.Close()
	if _, err := c.Status(context.Background(), Caller{}); err == nil {
		t.Fatal("status succeeded with empty allow list")
	}
}

func TestUnixPeerCredReal(t *testing.T) {
	sock := filepath.Join(shortDir(t), "p.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := net.Dial("unix", sock)
		if err == nil {
			time.Sleep(200 * time.Millisecond)
			c.Close()
		}
	}()
	c, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pc, err := UnixPeerCred(c)
	if err != nil {
		t.Fatal(err)
	}
	if pc.UID != uint32(os.Getuid()) || pc.GID != uint32(os.Getgid()) || pc.PID != int32(os.Getpid()) {
		t.Errorf("peer cred = %+v, want uid %d gid %d pid %d", pc, os.Getuid(), os.Getgid(), os.Getpid())
	}
}

func TestListenSocketFile(t *testing.T) {
	t.Run("mode 0660 and removed on close", func(t *testing.T) {
		sock := filepath.Join(shortDir(t), "sub", "a.sock")
		ln, err := Listen(sock)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Lstat(sock)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Type() != os.ModeSocket || fi.Mode().Perm() != 0o660 {
			t.Errorf("mode = %v, want socket 0660", fi.Mode())
		}
		ln.Close()
		if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("socket not removed on close: %v", err)
		}
	})
	t.Run("stale socket replaced", func(t *testing.T) {
		sock := filepath.Join(shortDir(t), "a.sock")
		old, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		old.SetUnlinkOnClose(false)
		old.Close() // leaves a dead socket file behind
		ln, err := Listen(sock)
		if err != nil {
			t.Fatalf("Listen over stale socket: %v", err)
		}
		ln.Close()
	})
	t.Run("live socket refused", func(t *testing.T) {
		sock := filepath.Join(shortDir(t), "a.sock")
		live, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer live.Close()
		go func() {
			for {
				c, err := live.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		if ln, err := Listen(sock); err == nil {
			ln.Close()
			t.Fatal("Listen took over a live socket")
		}
	})
	t.Run("regular file refused and kept", func(t *testing.T) {
		sock := filepath.Join(shortDir(t), "a.sock")
		if err := os.WriteFile(sock, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ln, err := Listen(sock); err == nil {
			ln.Close()
			t.Fatal("Listen replaced a regular file")
		}
		if b, err := os.ReadFile(sock); err != nil || string(b) != "keep" {
			t.Errorf("file damaged: %q %v", b, err)
		}
	})
	t.Run("symlink refused", func(t *testing.T) {
		d := shortDir(t)
		target := filepath.Join(d, "target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(d, "a.sock")
		if err := os.Symlink(target, sock); err != nil {
			t.Fatal(err)
		}
		if ln, err := Listen(sock); err == nil {
			ln.Close()
			t.Fatal("Listen replaced a symlink")
		}
		if _, err := os.Stat(target); err != nil {
			t.Errorf("symlink target damaged: %v", err)
		}
	})
	t.Run("relative path refused", func(t *testing.T) {
		if ln, err := Listen("agent.sock"); err == nil {
			ln.Close()
			t.Fatal("relative path accepted")
		}
	})
}

func TestServeShutdownAndSocketCleanup(t *testing.T) {
	sock := filepath.Join(shortDir(t), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	fb := &fakeBackend{}
	go func() {
		s := &Server{Backend: fb, AllowedUIDs: []uint32{uint32(os.Getuid())}, Logger: quietLogger()}
		errc <- s.Serve(ctx, sock)
	}()
	c := NewClient(sock, WithTimeout(2*time.Second))
	defer c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := c.Status(context.Background(), Caller{}); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("server never came up: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Serve did not return")
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
	if _, err := c.Status(context.Background(), Caller{}); !IsUnavailable(err) {
		t.Errorf("after shutdown err = %v, want unavailable", err)
	}
}

func TestClientTimeout(t *testing.T) {
	fb := &fakeBackend{block: make(chan struct{})}
	sock := startServer(t, &Server{Backend: fb, AllowedUIDs: []uint32{uint32(os.Getuid())}, ShutdownGrace: time.Second})
	t.Cleanup(func() { close(fb.block) })
	c := NewClient(sock, WithTimeout(150*time.Millisecond))
	defer c.Close()
	start := time.Now()
	_, err := c.Status(context.Background(), Caller{})
	if err == nil {
		t.Fatal("expected timeout")
	}
	if !IsUnavailable(err) {
		t.Errorf("IsUnavailable(%v) = false", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("timeout took %v", time.Since(start))
	}
}

func TestClientNoSocket(t *testing.T) {
	c := NewClient(filepath.Join(shortDir(t), "missing.sock"))
	defer c.Close()
	_, err := c.Status(context.Background(), Caller{})
	if err == nil || !IsUnavailable(err) {
		t.Fatalf("err = %v, want unavailable", err)
	}
	if IsUnavailable(ErrNotFound) || IsUnavailable(nil) {
		t.Error("IsUnavailable true for API error/nil")
	}
}

func TestHandlerWithoutCredRefuses(t *testing.T) {
	// The bare handler (e.g. mounted on another listener by mistake) refuses
	// requests that did not pass the peer-credential check.
	fb := &fakeBackend{}
	s := &Server{Backend: fb, Logger: quietLogger()}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"code":"forbidden"`) {
		t.Errorf("got %d %s, want 403 forbidden", rec.Code, rec.Body.String())
	}
	if calls, _, _ := fb.snapshot(); len(calls) != 0 {
		t.Errorf("backend called: %v", calls)
	}
}

func TestListenGroup(t *testing.T) {
	tests := []struct {
		name    string
		gid     func() int
		wantErr bool
	}{
		{"own primary group", os.Getgid, false},
		{"keep group", func() int { return -1 }, false},
		// An unprivileged process cannot hand the socket to root's group;
		// the listener must then fail instead of serving an unreachable socket.
		{"foreign group fails", func() int { return 0 }, os.Getuid() != 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.gid() == os.Getgid() && tt.name == "foreign group fails" {
				t.Skip("running with gid 0")
			}
			sock := filepath.Join(shortDir(t), "g.sock")
			ln, err := ListenGroup(sock, tt.gid())
			if tt.wantErr {
				if err == nil {
					ln.Close()
					t.Fatal("ListenGroup succeeded, want error")
				}
				if _, serr := os.Lstat(sock); !errors.Is(serr, os.ErrNotExist) {
					t.Errorf("socket left behind after failed chown: %v", serr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			fi, err := os.Lstat(sock)
			if err != nil {
				t.Fatal(err)
			}
			st := fi.Sys().(*syscall.Stat_t)
			want := tt.gid()
			if want < 0 {
				want = os.Getgid()
			}
			if fi.Mode().Perm() != 0o660 || int(st.Gid) != want {
				t.Errorf("mode %v gid %d, want 0660 gid %d", fi.Mode().Perm(), st.Gid, want)
			}
		})
	}
}

func TestAllowUIDFuncIsConsultedPerConnection(t *testing.T) {
	fb := &fakeBackend{}
	var allow atomic.Bool
	sock := startServer(t, &Server{Backend: fb, AllowUID: func(uid uint32) bool {
		return allow.Load() && uid == uint32(os.Getuid())
	}})
	c := NewClient(sock, WithTimeout(3*time.Second))
	defer c.Close()
	if _, err := c.Status(context.Background(), Caller{}); err == nil {
		t.Fatal("status succeeded before the uid was allowed")
	}
	allow.Store(true)
	c2 := NewClient(sock, WithTimeout(3*time.Second))
	defer c2.Close()
	if _, err := c2.Status(context.Background(), Caller{}); err != nil {
		t.Fatalf("status after allowing the uid: %v", err)
	}
}
