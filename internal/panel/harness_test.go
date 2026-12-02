package panel

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// ---- fake agent ----

// fakeAgent implements agentapi.Backend on a writable store, like the real
// agent, and records every call. It is served on a temp unix socket so the
// panel talks to it through the real agentapi client.
type fakeAgent struct {
	h *harness

	mu        sync.Mutex
	calls     []string
	passwords map[string]string
	attempts  int
	down      bool
}

func (f *fakeAgent) rec(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeAgent) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeAgent) hasCall(prefix string) bool {
	for _, c := range f.callLog() {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeAgent) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

var _ agentapi.Backend = (*fakeAgent)(nil)

func (f *fakeAgent) Status(context.Context, agentapi.Caller) (agentapi.StatusResponse, error) {
	if f.down {
		return agentapi.StatusResponse{}, agentapi.ErrUnavailable
	}
	return agentapi.StatusResponse{
		Version: "test-agent", Running: []agentapi.ActiveRun{},
		Locks:          []agentapi.LockHolder{{RunKey: "run-2", Volume: "v1", Upstream: "up.example"}},
		NotifyChannels: []string{"telegram:1"}, Warnings: []string{"agent warning <b>x</b>"},
	}, nil
}
func (f *fakeAgent) Run(_ context.Context, c agentapi.Caller, id string) (agentapi.RunResponse, error) {
	f.rec("Run %s %s", c.Actor, id)
	return agentapi.RunResponse{RunID: 99, MirrorID: id, State: "queued"}, nil
}
func (f *fakeAgent) Stop(_ context.Context, c agentapi.Caller, id string) (agentapi.RunResponse, error) {
	f.rec("Stop %s %s", c.Actor, id)
	return agentapi.RunResponse{MirrorID: id}, nil
}
func (f *fakeAgent) Pause(ctx context.Context, c agentapi.Caller, id string) (agentapi.PauseResponse, error) {
	f.rec("Pause %s %s", c.Actor, id)
	return agentapi.PauseResponse{MirrorID: id, Paused: true}, f.h.rw.SetPaused(ctx, id, true)
}
func (f *fakeAgent) Resume(ctx context.Context, c agentapi.Caller, id string) (agentapi.PauseResponse, error) {
	f.rec("Resume %s %s", c.Actor, id)
	return agentapi.PauseResponse{MirrorID: id}, f.h.rw.SetPaused(ctx, id, false)
}
func (f *fakeAgent) Reload(_ context.Context, c agentapi.Caller) (agentapi.ReloadResponse, error) {
	f.rec("Reload %s", c.Actor)
	return agentapi.ReloadResponse{Warnings: []string{"w1"}}, nil
}
func (f *fakeAgent) Purge(_ context.Context, c agentapi.Caller, id, p string) (agentapi.PurgeResponse, error) {
	f.rec("Purge %s %s %q", c.Actor, id, p)
	return agentapi.PurgeResponse{OnDemandID: id, Path: p, RemovedFiles: 3, RemovedBytes: 4096}, nil
}
func (f *fakeAgent) CreateUser(ctx context.Context, c agentapi.Caller, r agentapi.CreateUserRequest) (agentapi.UserInfo, error) {
	f.rec("CreateUser %s %s %s", c.Actor, r.Name, r.Role)
	id, err := f.h.rw.CreateUser(ctx, store.User{Name: r.Name, Role: r.Role, PasswordHash: "x", Active: true}, f.h.clock().Unix())
	return agentapi.UserInfo{ID: id, Name: r.Name, Role: r.Role}, err
}
func (f *fakeAgent) SetPassword(_ context.Context, c agentapi.Caller, name string, r agentapi.SetPasswordRequest) (agentapi.SetPasswordResponse, error) {
	f.rec("SetPassword %s %s %s", c.Actor, name, r.Password)
	return agentapi.SetPasswordResponse{SessionsRevoked: 1}, nil
}
func (f *fakeAgent) SetRole(_ context.Context, c agentapi.Caller, name string, r agentapi.SetRoleRequest) (agentapi.RevokeSessionsResponse, error) {
	f.rec("SetRole %s %s %s", c.Actor, name, r.Role)
	return agentapi.RevokeSessionsResponse{}, nil
}
func (f *fakeAgent) RevokeSessions(_ context.Context, c agentapi.Caller, name string) (agentapi.RevokeSessionsResponse, error) {
	f.rec("RevokeSessions %s %s", c.Actor, name)
	return agentapi.RevokeSessionsResponse{SessionsRevoked: 2}, nil
}

// fakeEnrollNonce + user name is the enrolment ticket the fake agent issues.
const fakeEnrollNonce = "fake-enrol-nonce-"

func (f *fakeAgent) EnrollTOTP(ctx context.Context, c agentapi.Caller, name string, r agentapi.EnrollTOTPRequest) error {
	f.rec("EnrollTOTP %s %s", c.Actor, name)
	if r.Nonce != fakeEnrollNonce+name { // the panel must pass the login's ticket
		return agentapi.Errorf(agentapi.CodeConflict, "enrolment ticket no longer valid")
	}
	ok, _ := totp.ValidateCustom(r.Code, r.Secret, f.h.clock(), totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if !ok {
		return agentapi.Errorf(agentapi.CodeInvalidCredentials, "invalid totp code")
	}
	u, err := f.h.rw.GetUserByName(ctx, name)
	if err != nil {
		return err
	}
	return f.h.rw.SetTOTPSecret(ctx, u.ID, r.Secret)
}
func (f *fakeAgent) ResetTOTP(_ context.Context, c agentapi.Caller, name string) error {
	f.rec("ResetTOTP %s %s", c.Actor, name)
	return nil
}
func (f *fakeAgent) CreateSession(ctx context.Context, c agentapi.Caller, r agentapi.CreateSessionRequest) (agentapi.CreateSessionResponse, error) {
	f.rec("CreateSession %s", c.Actor)
	now := f.h.clock().Unix()
	exp := now + int64(SessionLifetime/time.Second)
	return agentapi.CreateSessionResponse{ExpiresAt: exp}, f.h.rw.CreateSession(ctx, store.Session{
		TokenHash: r.TokenHash, UserID: r.UserID, CSRF: r.CSRF, CreatedAt: now, LastSeenAt: now, ExpiresAt: exp, IP: r.IP, UserAgent: r.UserAgent,
	})
}
func (f *fakeAgent) TouchSession(ctx context.Context, c agentapi.Caller, hash string) error {
	f.rec("TouchSession %s", c.Actor)
	return f.h.rw.TouchSession(ctx, hash, f.h.clock().Unix())
}
func (f *fakeAgent) DeleteSession(ctx context.Context, c agentapi.Caller, hash string) error {
	f.rec("DeleteSession %s", c.Actor)
	return f.h.rw.DeleteSession(ctx, hash)
}
func (f *fakeAgent) ValidateLogin(ctx context.Context, c agentapi.Caller, r agentapi.LoginRequest) (agentapi.LoginResponse, error) {
	f.rec("ValidateLogin %s %s %s", c.Actor, r.Name, r.IP)
	f.mu.Lock()
	pw, ok := f.passwords[r.Name]
	f.mu.Unlock()
	u, err := f.h.rw.GetUserByName(ctx, r.Name)
	if !ok || err != nil || pw != r.Password {
		return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeInvalidCredentials, "invalid user name or password")
	}
	if u.TOTPSecret != "" {
		if r.TOTP == "" {
			return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeTOTPRequired, "totp code required")
		}
		ok, _ := totp.ValidateCustom(r.TOTP, u.TOTPSecret, f.h.clock(), totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if !ok {
			return agentapi.LoginResponse{}, agentapi.Errorf(agentapi.CodeInvalidCredentials, "invalid user name or password")
		}
	}
	res := agentapi.LoginResponse{
		User:                   agentapi.UserInfo{ID: u.ID, Name: u.Name, Role: u.Role},
		TOTPEnrollmentRequired: u.Role == store.RoleAdmin && u.TOTPSecret == "",
	}
	if res.TOTPEnrollmentRequired {
		res.EnrollmentNonce = fakeEnrollNonce + u.Name
	}
	return res, nil
}
func (f *fakeAgent) RecordLoginAttempt(_ context.Context, c agentapi.Caller, r agentapi.LoginAttemptRequest) error {
	f.rec("RecordLoginAttempt %s", r.IP)
	f.mu.Lock()
	f.attempts++
	f.mu.Unlock()
	return nil
}
func (f *fakeAgent) Audit(ctx context.Context, c agentapi.Caller, r agentapi.AuditRequest) error {
	f.rec("Audit %s %s", c.Actor, r.Action)
	return nil
}
func (f *fakeAgent) MarkNotificationsRead(ctx context.Context, c agentapi.Caller, r agentapi.MarkReadRequest) (agentapi.MarkReadResponse, error) {
	f.rec("MarkRead %s all=%t ids=%v", c.Actor, r.All, r.IDs)
	var n int64
	var err error
	if r.All {
		n, err = f.h.rw.MarkRead(ctx)
	} else {
		n, err = f.h.rw.MarkRead(ctx, r.IDs...)
	}
	return agentapi.MarkReadResponse{Marked: n}, err
}

// ---- harness ----

type harness struct {
	t        *testing.T
	root     string
	cfgDir   string
	stateDir string
	odRoot   string
	rw, ro   *store.Store
	agent    *fakeAgent
	srv      *Server
	handler  http.Handler

	mu  sync.Mutex
	now time.Time
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// shortDir is a temp dir with a short path (unix socket paths are ≤108 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "pnl")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

const testGlobal = `state_dir: %[1]s/state
timezone: Asia/Tehran
volumes:
  - id: v1
    mount: %[1]s/vol
    min_free: 1G
    warn_pct: 80
    crit_pct: 90
`

const testMirrors = `mirrors:
  - id: m1
    name: Mirror One
    category: debian
    volume: v1
    path: %[1]s/vol/m1
    enabled: true
    upstreams: ["rsync://up.example/m1"]
    schedule: "0 */6 * * *"
    profile: rsync-archive
    excludes: ["*.tmp"]
    health: {kind: apt}
  - id: m2
    name: Mirror <Two>
    category: rhel
    volume: v1
    path: %[1]s/vol/m2
    enabled: false
    upstreams: ["rsync://up2.example/m2"]
    schedule: "0 0 * * *"
    profile: rsync-plain
    health: {kind: generic, sentinel: TIME}
`

const testOnDemand = `mirrors:
  - id: od1
    domain: od1.example.com
    enabled: true
    origin: https://origin.example.com/base
    root: %[1]s/vol/od1
`

func newHarness(t *testing.T) *harness {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	h := &harness{
		t: t, root: root, cfgDir: filepath.Join(root, "etc"), stateDir: filepath.Join(root, "state"),
		odRoot: filepath.Join(root, "vol", "od1"), now: time.Unix(1_800_000_000, 0),
	}
	for _, d := range []string{h.cfgDir, h.stateDir, h.odRoot, filepath.Join(root, "vol", "m1")} {
		must(t, os.MkdirAll(d, 0o755))
	}
	write := func(name, tmpl string) {
		must(t, os.WriteFile(filepath.Join(h.cfgDir, name), []byte(fmt.Sprintf(tmpl, root)), 0o644))
	}
	write("mirrord.yaml", testGlobal)
	write("mirrors.yaml", testMirrors)
	write("ondemand.yaml", testOnDemand)
	if _, err := config.Load(h.cfgDir); err != nil {
		t.Fatalf("test config invalid: %v", err)
	}

	dbPath := filepath.Join(h.stateDir, "mirrord.db")
	h.rw, err = store.Open(dbPath, false)
	must(t, err)
	t.Cleanup(func() { h.rw.Close() })
	h.ro, err = store.Open(dbPath, true)
	must(t, err)
	t.Cleanup(func() { h.ro.Close() })

	h.agent = &fakeAgent{h: h, passwords: map[string]string{}}
	sock := filepath.Join(shortDir(t), "agent.sock")
	ln, err := agentapi.Listen(sock)
	must(t, err)
	as := &agentapi.Server{Backend: h.agent, AllowedUIDs: []uint32{uint32(os.Getuid())}, Logger: quiet()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = as.ServeListener(ctx, ln) }()
	client := agentapi.NewClient(sock, agentapi.WithTimeout(10*time.Second))
	t.Cleanup(func() { client.Close(); cancel(); <-done })

	h.srv, err = New(Options{
		ConfigDir: h.cfgDir, Store: h.ro, Agent: client, Logger: quiet(), Now: h.clock, Version: "v-test",
		SSETick: 20 * time.Millisecond, SSEMaxDuration: 10 * time.Second,
		// httptest.NewRequest's peer is 192.0.2.1: the "proxy" whose
		// X-Real-IP the browsers set.
		TrustedProxies: []netip.Addr{netip.MustParseAddr("192.0.2.1")},
	})
	must(t, err)
	h.handler = h.srv.Handler()
	h.seed()
	return h
}

// seed fills the DB with one of everything the pages show.
func (h *harness) seed() {
	t, ctx, now := h.t, context.Background(), h.clock().Unix()
	must(t, h.rw.EnsureMirrorState(ctx, "m1", "m2"))
	must(t, h.rw.UpdateHealth(ctx, "m1", store.HealthHealthy, "fresh <script>alert(1)</script>", now-60))
	must(t, h.rw.RecordRunOutcome(ctx, "m1", store.RunOutcome{At: now - 3600, Success: true, Changed: true}))
	must(t, h.rw.UpdateHealth(ctx, "m2", store.HealthStale, "old", now-60))
	_, err := h.rw.InsertHealthCheck(ctx, store.HealthCheck{MirrorID: "m1", TS: now - 60, State: store.HealthHealthy, LocalMtime: now - 100, UpstreamMtime: now - 100, Detail: "ok"})
	must(t, err)
	// Run 1: finished with a log; run 2: running on m2 with a log.
	id1, err := h.rw.Enqueue(ctx, store.NewRun{MirrorID: "m1", Trigger: store.TriggerSchedule, QueuedAt: now - 7200})
	must(t, err)
	_, _, err = h.rw.ClaimNext(ctx, now-7100, nil)
	must(t, err)
	must(t, h.rw.MarkRunning(ctx, id1, 4242, "boot", "rsync://up.example/m1", h.logFile(id1, "line one\nline <two>\n")))
	ec := int64(0)
	must(t, h.rw.Finish(ctx, id1, store.RunResult{State: store.StateSuccess, FinishedAt: now - 7000, ExitCode: &ec}))
	_, err = h.rw.AddRunEvent(ctx, id1, now-7000, "info", "finished")
	must(t, err)
	id2, err := h.rw.Enqueue(ctx, store.NewRun{MirrorID: "m2", Trigger: store.TriggerManual, QueuedAt: now - 100})
	must(t, err)
	_, _, err = h.rw.ClaimNext(ctx, now-90, nil)
	must(t, err)
	must(t, h.rw.MarkRunning(ctx, id2, 4343, "boot", "rsync://up2.example/m2", h.logFile(id2, "started\n")))

	must(t, h.rw.UpsertVolume(ctx, store.VolumeRow{ID: "v1", Mount: h.root + "/vol", Mounted: true, OK: true, TotalBytes: 1000, FreeBytes: 150, CheckedAt: now - 30}))
	for i := range 10 {
		must(t, h.rw.AddVolumeSample(ctx, store.VolumeSample{VolumeID: "v1", TS: now - int64(i)*86400, TotalBytes: 1000, FreeBytes: int64(100 + i*20)}))
	}
	_, err = h.rw.InsertNotification(ctx, store.Notification{TS: now - 50, Event: "mirror_stale", Subject: "m2", Severity: "warn", Message: "m2 is <stale>", DedupKey: "k1", Delivered: `{"telegram:1":"ok"}`})
	must(t, err)
	_, err = h.rw.AppendAudit(ctx, store.AuditEntry{TS: now - 40, Actor: "ctl:root", Action: "user.create", Target: "m1", Detail: "run 1", IP: "192.0.2.1"})
	must(t, err)
	must(t, h.rw.AddOndemandStats(ctx, store.OndemandStats{MirrorID: "od1", Hour: store.HourOf(now), Hits: 30, Misses: 10, BytesServed: 1 << 20},
		store.OndemandStats{MirrorID: "od1", Hour: store.HourOf(now) - 3600, Hits: 5, Misses: 5}))
	must(t, h.rw.UpsertOndemandCache(ctx, store.OndemandCache{MirrorID: "od1", Files: 2, Bytes: 2048, ScannedAt: now - 10}))
	must(t, os.MkdirAll(filepath.Join(h.odRoot, "pool", "main"), 0o755))
	must(t, os.WriteFile(filepath.Join(h.odRoot, "pool", "main", "a.deb"), []byte("abc"), 0o644))
	must(t, os.WriteFile(filepath.Join(h.odRoot, "pool", "main", ".od-tmp-123.part"), []byte("x"), 0o644))
	must(t, os.WriteFile(filepath.Join(h.odRoot, "ü file+1.txt"), []byte("x"), 0o644))
}

// logFile writes a run log under <state>/logs and returns its path.
func (h *harness) logFile(id int64, content string) string {
	p := filepath.Join(h.stateDir, "logs", "runs", "2027", "01", "15", fmt.Sprintf("run-%d.log", id))
	must(h.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(h.t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// addUser creates a user; admins get a TOTP secret unless enrolled=false.
func (h *harness) addUser(name, role, password string, withTOTP bool) (store.User, string) {
	h.t.Helper()
	secret := ""
	if withTOTP {
		key, err := totp.Generate(totp.GenerateOpts{Issuer: "mirrord", AccountName: name})
		must(h.t, err)
		secret = key.Secret()
	}
	id, err := h.rw.CreateUser(context.Background(), store.User{Name: name, Role: role, PasswordHash: "x", TOTPSecret: secret, Active: true}, h.clock().Unix())
	must(h.t, err)
	h.agent.mu.Lock()
	h.agent.passwords[name] = password
	h.agent.mu.Unlock()
	u, err := h.rw.GetUser(context.Background(), id)
	must(h.t, err)
	return u, secret
}

func (h *harness) code(secret string) string {
	c, err := totp.GenerateCodeCustom(secret, h.clock(), totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	must(h.t, err)
	return c
}

// ---- browser ----

// browser keeps cookies (manually: the panel's cookies are Secure and the
// tests talk plain HTTP to the handler).
type browser struct {
	h       *harness
	cookies map[string]string
	ip      string
}

func (h *harness) browser() *browser {
	return &browser{h: h, cookies: map[string]string{}, ip: "203.0.113.7"}
}

type resp struct {
	code int
	body string
	hdr  http.Header
}

func (b *browser) do(method, path string, form url.Values, hdr map[string]string) resp {
	b.h.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("X-Real-IP", b.ip)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for k, v := range b.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	rec := httptest.NewRecorder()
	b.h.handler.ServeHTTP(rec, req)
	res := rec.Result()
	for _, c := range res.Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	data, _ := io.ReadAll(res.Body)
	return resp{code: res.StatusCode, body: string(data), hdr: res.Header}
}

func (b *browser) get(path string) resp { return b.do(http.MethodGet, path, nil, nil) }

func (b *browser) post(path string, form url.Values) resp {
	return b.do(http.MethodPost, path, form, nil)
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// csrf returns the CSRF token rendered into a page.
func csrfOf(t *testing.T, page string) string {
	t.Helper()
	m := csrfRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no csrf field in page")
	}
	return m[1]
}

// login signs in through the real form and returns the session CSRF token.
func (b *browser) login(name, password, code string) string {
	t := b.h.t
	t.Helper()
	page := b.get("/login")
	if page.code != http.StatusOK {
		t.Fatalf("GET /login: %d", page.code)
	}
	r := b.post("/login", url.Values{"csrf": {csrfOf(t, page.body)}, "name": {name}, "password": {password}, "totp": {code}, "next": {"/"}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/" {
		t.Fatalf("login %s: %d %q\n%s", name, r.code, r.hdr.Get("Location"), r.body)
	}
	if b.cookies[sessionCookie] == "" {
		t.Fatal("no session cookie")
	}
	dash := b.get("/")
	if dash.code != http.StatusOK {
		t.Fatalf("dashboard after login: %d", dash.code)
	}
	return csrfOf(t, dash.body)
}

// loginAs creates a user of role and logs in.
func (h *harness) loginAs(name, role string) (*browser, string) {
	h.t.Helper()
	_, secret := h.addUser(name, role, "password-"+name, role == store.RoleAdmin)
	b := h.browser()
	code := ""
	if secret != "" {
		code = h.code(secret)
	}
	return b, b.login(name, "password-"+name, code)
}
