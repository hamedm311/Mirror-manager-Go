package panel

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
	"github.com/hamedm311/Mirror-manager-Go/web"
)

// Agent is the subset of the agent API the panel uses; *agentapi.Client
// implements it.
type Agent interface {
	Status(ctx context.Context, c agentapi.Caller) (agentapi.StatusResponse, error)
	Run(ctx context.Context, c agentapi.Caller, mirrorID string) (agentapi.RunResponse, error)
	Stop(ctx context.Context, c agentapi.Caller, mirrorID string) (agentapi.RunResponse, error)
	Pause(ctx context.Context, c agentapi.Caller, mirrorID string) (agentapi.PauseResponse, error)
	Resume(ctx context.Context, c agentapi.Caller, mirrorID string) (agentapi.PauseResponse, error)
	Reload(ctx context.Context, c agentapi.Caller) (agentapi.ReloadResponse, error)
	Purge(ctx context.Context, c agentapi.Caller, ondemandID, path string) (agentapi.PurgeResponse, error)

	CreateUser(ctx context.Context, c agentapi.Caller, req agentapi.CreateUserRequest) (agentapi.UserInfo, error)
	SetPassword(ctx context.Context, c agentapi.Caller, name string, req agentapi.SetPasswordRequest) (agentapi.SetPasswordResponse, error)
	SetRole(ctx context.Context, c agentapi.Caller, name string, req agentapi.SetRoleRequest) (agentapi.RevokeSessionsResponse, error)
	RevokeSessions(ctx context.Context, c agentapi.Caller, name string) (agentapi.RevokeSessionsResponse, error)
	EnrollTOTP(ctx context.Context, c agentapi.Caller, name string, req agentapi.EnrollTOTPRequest) error
	ResetTOTP(ctx context.Context, c agentapi.Caller, name string) error

	CreateSession(ctx context.Context, c agentapi.Caller, req agentapi.CreateSessionRequest) (agentapi.CreateSessionResponse, error)
	TouchSession(ctx context.Context, c agentapi.Caller, tokenHash string) error
	DeleteSession(ctx context.Context, c agentapi.Caller, tokenHash string) error
	ValidateLogin(ctx context.Context, c agentapi.Caller, req agentapi.LoginRequest) (agentapi.LoginResponse, error)
	RecordLoginAttempt(ctx context.Context, c agentapi.Caller, req agentapi.LoginAttemptRequest) error
	Audit(ctx context.Context, c agentapi.Caller, req agentapi.AuditRequest) error

	MarkNotificationsRead(ctx context.Context, c agentapi.Caller, req agentapi.MarkReadRequest) (agentapi.MarkReadResponse, error)
}

var _ Agent = (*agentapi.Client)(nil)

// Limits and timeouts.
const (
	SessionIdle     = 30 * time.Minute // same as the agent
	SessionLifetime = 12 * time.Hour
	// touchEvery bounds how often a request extends its session.
	touchEvery = time.Minute
	// maxFormBytes bounds every request body (forms only).
	maxFormBytes = 64 << 10
	// agentTimeout bounds agent calls made while rendering a page.
	agentTimeout = 3 * time.Second
	// slowAgentTimeout bounds reload and purge (a whole-cache purge can be slow).
	slowAgentTimeout = 2 * time.Minute
)

// Options configures a Server.
type Options struct {
	// ConfigDir holds mirrord.yaml, mirrors.yaml and ondemand.yaml (read only).
	ConfigDir string
	// Store is the database, opened read-only.
	Store *store.Store
	// Agent is the agent API client.
	Agent Agent
	// StateDir overrides the config's state_dir (run logs live in
	// <state_dir>/logs). Empty uses the config.
	StateDir string
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// Now is the clock (tests); defaults to time.Now.
	Now func() time.Time
	// Version is shown in the footer.
	Version string
	// TrustedIPHeader names the header carrying the client IP set by the
	// reverse proxy (default X-Real-IP). It is honoured only for requests
	// from a trusted proxy (ProxyUIDs / TrustedProxies); any other client
	// is identified by its own address (unix socket: 127.0.0.1), so a local
	// process cannot pick a fresh IP per login attempt.
	TrustedIPHeader string
	// ProxyUIDs are the peer uids (SO_PEERCRED, see ConnContext) whose
	// unix-socket connections may set TrustedIPHeader: the nginx worker user.
	ProxyUIDs []int
	// TrustedProxies are the TCP peer addresses that may set
	// TrustedIPHeader (loopback TCP listener only; empty = none).
	TrustedProxies []netip.Addr
	// SSETick is how often a live log tail polls its file (default 1 s).
	SSETick time.Duration
	// SSEMaxDuration bounds one live log stream (default 30 min; the
	// browser reconnects with Last-Event-ID).
	SSEMaxDuration time.Duration
}

// Server is the panel's HTTP handler.
type Server struct {
	opts   Options
	st     *store.Store
	agent  Agent
	log    *slog.Logger
	now    func() time.Time
	cfg    *configCache
	i18n   map[string]*catalog
	static fs.FS

	enrollMu sync.Mutex
	enroll   map[string]*enrollTicket

	sseSlots chan struct{}
}

// New validates opts and returns a Server.
func New(opts Options) (*Server, error) {
	if opts.Store == nil || opts.Agent == nil || opts.ConfigDir == "" {
		return nil, errors.New("panel: Store, Agent and ConfigDir are required")
	}
	if !opts.Store.ReadOnly() {
		return nil, errors.New("panel: the store must be opened read-only")
	}
	cats, err := loadCatalogs()
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(web.Static, "static")
	if err != nil {
		return nil, err
	}
	s := &Server{
		opts: opts, st: opts.Store, agent: opts.Agent, log: opts.Logger, now: opts.Now,
		cfg: newConfigCache(opts.ConfigDir), i18n: cats, static: static,
		enroll:   map[string]*enrollTicket{},
		sseSlots: make(chan struct{}, 32),
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.opts.TrustedIPHeader == "" {
		s.opts.TrustedIPHeader = "X-Real-IP"
	}
	if s.opts.SSETick <= 0 {
		s.opts.SSETick = time.Second
	}
	if s.opts.SSEMaxDuration <= 0 {
		s.opts.SSEMaxDuration = 30 * time.Minute
	}
	return s, nil
}

// stateDir is the agent's state directory (run logs).
func (s *Server) stateDir() string {
	if s.opts.StateDir != "" {
		return s.opts.StateDir
	}
	if c, _ := s.cfg.get(s.now()); c != nil && c.Global.StateDir != "" {
		return c.Global.StateDir
	}
	return "/var/lib/mirrord"
}

func (s *Server) logsDir() string { return filepath.Join(s.stateDir(), "logs") }

// Handler returns the panel's routes wrapped in the security middleware.
func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(s.recoverer, securityHeaders, s.limitBody, s.authenticate)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		s.renderError(w, r, http.StatusMethodNotAllowed, "err.method")
	})

	r.Handle("/static/*", s.staticHandler())
	r.Get("/lang/{lang}", s.handleLang)
	r.Get("/login", s.handleLoginForm)
	r.Post("/login", s.handleLogin)
	r.Get("/login/totp", s.handleEnrollForm)
	r.Post("/login/totp", s.handleEnroll)
	r.Get("/login/totp/qr.png", s.handleEnrollQR)

	viewer, operator, admin := s.require(roleViewer), s.require(roleOperator), s.require(roleAdmin)

	r.With(viewer).Post("/logout", s.handleLogout)
	r.With(viewer).Get("/", s.handleDashboard)
	r.With(viewer).Get("/partials/dashboard", s.handleDashboardPartial)
	r.With(viewer).Get("/mirrors", s.handleMirrors)
	r.With(viewer).Get("/mirrors/{id}", s.handleMirror)
	r.With(operator).Post("/mirrors/{id}/{action}", s.handleMirrorAction)
	r.With(viewer).Get("/runs/{id}", s.handleRun)
	r.With(viewer).Get("/runs/{id}/log", s.handleRunLog)
	r.With(viewer).Get("/queue", s.handleQueue)
	r.With(viewer).Get("/partials/queue", s.handleQueuePartial)
	r.With(viewer).Get("/volumes", s.handleVolumes)
	r.With(viewer).Get("/instant", s.handleInstantList)
	r.With(viewer).Get("/instant/{id}", s.handleInstant)
	r.With(viewer).Get("/instant/{id}/browse", s.handleInstantBrowse)
	r.With(operator).Post("/instant/{id}/purge", s.handleInstantPurge)
	r.With(viewer).Get("/notifications", s.handleNotifications)
	r.With(operator).Post("/notifications/read", s.handleNotificationsRead)
	r.With(operator).Get("/config", s.handleConfig)
	r.With(admin).Post("/config/reload", s.handleConfigReload)
	r.With(admin).Get("/users", s.handleUsers)
	r.With(admin).Post("/users", s.handleUserCreate)
	r.With(admin).Post("/users/{name}/{action}", s.handleUserAction)
	r.With(admin).Get("/audit", s.handleAudit)
	return r
}
