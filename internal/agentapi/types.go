package agentapi

import (
	"context"
	"net/netip"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Header names carrying the per-request caller identity.
const (
	HeaderActor    = "X-Mirrord-Actor"
	HeaderClientIP = "X-Mirrord-Client-IP"
)

// MaxBodyBytes bounds every request body.
const MaxBodyBytes = 64 << 10

// Roles accepted by CreateUserRequest (same values as the users.role column).
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

// Caller identifies who asked. Actor and IP are sent by the client (headers);
// UID/GID/PID are filled in by the server from SO_PEERCRED and ignored when
// sent by a client.
type Caller struct {
	Actor string // e.g. "panel:alice", "ctl:root"; required for mutations
	IP    string // end-user IP as seen by the panel; optional
	UID   uint32
	GID   uint32
	PID   int32
}

// Backend is implemented by the agent. Every method receives an
// already-validated request; mutating methods must audit the action using
// Caller.Actor. Return *Error (or wrap an Err* sentinel) to pick the error
// code; any other error becomes "internal".
type Backend interface {
	Status(ctx context.Context, c Caller) (StatusResponse, error)

	Run(ctx context.Context, c Caller, mirrorID string) (RunResponse, error)
	Stop(ctx context.Context, c Caller, mirrorID string) (RunResponse, error)
	Pause(ctx context.Context, c Caller, mirrorID string) (PauseResponse, error)
	Resume(ctx context.Context, c Caller, mirrorID string) (PauseResponse, error)
	Reload(ctx context.Context, c Caller) (ReloadResponse, error)
	Purge(ctx context.Context, c Caller, ondemandID, path string) (PurgeResponse, error)

	CreateUser(ctx context.Context, c Caller, req CreateUserRequest) (UserInfo, error)
	SetPassword(ctx context.Context, c Caller, name string, req SetPasswordRequest) (SetPasswordResponse, error)

	CreateSession(ctx context.Context, c Caller, req CreateSessionRequest) (CreateSessionResponse, error)
	TouchSession(ctx context.Context, c Caller, tokenHash string) error
	DeleteSession(ctx context.Context, c Caller, tokenHash string) error

	// ValidateLogin checks the shared per-IP rate limit and the account
	// lockout, verifies password (+TOTP when enrolled/required) and records
	// the attempt. It never creates a session.
	ValidateLogin(ctx context.Context, c Caller, req LoginRequest) (LoginResponse, error)
	// RecordLoginAttempt records a failed attempt detected by the panel
	// (e.g. CSRF failure on the login form) against the shared rate limit.
	RecordLoginAttempt(ctx context.Context, c Caller, req LoginAttemptRequest) error

	// Audit appends a panel-originated audit entry (login, logout, …).
	Audit(ctx context.Context, c Caller, req AuditRequest) error

	// SetRole changes a user's role and revokes the user's sessions.
	SetRole(ctx context.Context, c Caller, name string, req SetRoleRequest) (RevokeSessionsResponse, error)
	// RevokeSessions deletes every session of a user.
	RevokeSessions(ctx context.Context, c Caller, name string) (RevokeSessionsResponse, error)
	// EnrollTOTP verifies req.Code against req.Secret and stores the secret
	// for a user who has none.
	EnrollTOTP(ctx context.Context, c Caller, name string, req EnrollTOTPRequest) error
	// ResetTOTP clears a user's TOTP secret and revokes the user's sessions.
	ResetTOTP(ctx context.Context, c Caller, name string) error
	// MarkNotificationsRead marks the given (or all) notifications read.
	MarkNotificationsRead(ctx context.Context, c Caller, req MarkReadRequest) (MarkReadResponse, error)
}

// ---- responses ----

// StatusResponse is the agent's live state for dashboards and `ctl status`.
type StatusResponse struct {
	Version        string       `json:"version"`
	PID            int          `json:"pid"`
	StartedAt      int64        `json:"started_at"`
	BootID         string       `json:"boot_id"`
	Shadow         bool         `json:"shadow"`
	ConfigLoadedAt int64        `json:"config_loaded_at"`
	ConfigError    string       `json:"config_error,omitempty"` // last rejected reload, if any
	Warnings       []string     `json:"warnings,omitempty"`     // operational problems (e.g. panel user unknown)
	Mirrors        int          `json:"mirrors"`
	Queued         int          `json:"queued"`
	Running        []ActiveRun  `json:"running"`
	Locks          []LockHolder `json:"locks"`
	// Health is the last health verdict of every configured mirror.
	Health []MirrorHealth `json:"health,omitempty"`
	// Volumes is the last sample of every configured volume.
	Volumes []VolumeStatus `json:"volumes,omitempty"`
	// NotifyChannels are the active notification channels.
	NotifyChannels []string `json:"notify_channels,omitempty"`
}

// MirrorHealth is a mirror's health and sync counters (mirror_state).
type MirrorHealth struct {
	MirrorID            string `json:"mirror_id"`
	Health              string `json:"health"` // healthy|lagging|stale|broken|unknown
	Detail              string `json:"detail,omitempty"`
	CheckedAt           int64  `json:"checked_at,omitempty"`
	LastSuccessAt       int64  `json:"last_success_at,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
	Paused              bool   `json:"paused,omitempty"`
}

// VolumeStatus is a volume's last sample (volumes table).
type VolumeStatus struct {
	ID         string  `json:"id"`
	Mount      string  `json:"mount"`
	Mounted    bool    `json:"mounted"`
	OK         bool    `json:"ok"`
	Detail     string  `json:"detail,omitempty"`
	TotalBytes int64   `json:"total_bytes,omitempty"`
	FreeBytes  int64   `json:"free_bytes,omitempty"`
	UsedPct    float64 `json:"used_pct,omitempty"`
	CheckedAt  int64   `json:"checked_at,omitempty"` // 0 = never sampled
}

// ActiveRun is one queued or running run.
type ActiveRun struct {
	RunID     int64  `json:"run_id"`
	MirrorID  string `json:"mirror_id"`
	State     string `json:"state"`
	Trigger   string `json:"trigger"`
	Upstream  string `json:"upstream,omitempty"`
	QueuedAt  int64  `json:"queued_at"`
	StartedAt int64  `json:"started_at,omitempty"`
	PID       int    `json:"pid,omitempty"`
}

// LockHolder is one slot held in the in-process limiter.
type LockHolder struct {
	RunKey   string `json:"run_key"`
	Volume   string `json:"volume,omitempty"`
	Upstream string `json:"upstream,omitempty"`
}

// RunResponse answers run/stop: the affected run and its state after the call
// (run: "queued"; stop: "cancelled" for a queued run, "running" with
// StopRequested for a running one).
type RunResponse struct {
	RunID         int64  `json:"run_id"`
	MirrorID      string `json:"mirror_id"`
	State         string `json:"state"`
	StopRequested bool   `json:"stop_requested,omitempty"`
}

// PauseResponse answers pause/resume.
type PauseResponse struct {
	MirrorID string `json:"mirror_id"`
	Paused   bool   `json:"paused"`
}

// ReloadResponse answers a successful reload. A rejected config is reported
// as CodeInvalid with the validation errors in the message.
type ReloadResponse struct {
	LoadedAt int64    `json:"loaded_at"`
	Mirrors  int      `json:"mirrors"`
	OnDemand int      `json:"ondemand"`
	Changed  bool     `json:"changed"`
	Warnings []string `json:"warnings,omitempty"`
}

// PurgeResponse answers a purge.
type PurgeResponse struct {
	OnDemandID   string `json:"ondemand_id"`
	Path         string `json:"path"` // "" = whole mirror
	RemovedFiles int64  `json:"removed_files"`
	RemovedBytes int64  `json:"removed_bytes"`
}

// UserInfo is the public view of a panel user.
type UserInfo struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// SetPasswordResponse answers a password change; all sessions of the user
// are revoked.
type SetPasswordResponse struct {
	SessionsRevoked int64 `json:"sessions_revoked"`
}

// CreateSessionResponse answers a session creation.
type CreateSessionResponse struct {
	ExpiresAt int64 `json:"expires_at"`
}

// LoginResponse answers a successful credential check.
type LoginResponse struct {
	User UserInfo `json:"user"`
	// TOTPEnrollmentRequired is set for an admin without a TOTP secret; the
	// panel must force enrolment before granting admin access.
	TOTPEnrollmentRequired bool `json:"totp_enrollment_required,omitempty"`
	// EnrollmentNonce accompanies TOTPEnrollmentRequired: a single-use
	// ticket (10 minutes) the panel must pass to EnrollTOTP.
	EnrollmentNonce string `json:"enrollment_nonce,omitempty"`
}

// ---- requests ----

// PurgeRequest is the body of POST /v1/ondemand/{id}/purge.
type PurgeRequest struct {
	Path string `json:"path"`
}

// CreateUserRequest is the body of POST /v1/users.
type CreateUserRequest struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	Password string `json:"password"`
}

// SetPasswordRequest is the body of POST /v1/users/{name}/password.
type SetPasswordRequest struct {
	Password string `json:"password"`
}

// CreateSessionRequest is the body of POST /v1/sessions. The panel generates
// the token and sends only its sha256 (hex); the agent sets the expiry.
type CreateSessionRequest struct {
	TokenHash string `json:"token_hash"`
	UserID    int64  `json:"user_id"`
	CSRF      string `json:"csrf"`
	IP        string `json:"ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
}

// LoginRequest is the body of POST /v1/login.
type LoginRequest struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	TOTP     string `json:"totp,omitempty"`
	IP       string `json:"ip"`
}

// LoginAttemptRequest is the body of POST /v1/login/attempts.
type LoginAttemptRequest struct {
	IP string `json:"ip"`
}

// AuditRequest is the body of POST /v1/audit.
type AuditRequest struct {
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ---- validation ----

var (
	// Same as config's id regex (mirror and instant-mirror ids).
	idRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	actorRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:+-]{0,63}$`)
	userNameRe  = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,31}$`)
	tokenHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	csrfRe      = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	totpRe      = regexp.MustCompile(`^[0-9]{6,8}$`)
	actionRe    = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
)

const (
	maxPassword  = 1024
	maxPurgePath = 1024
	maxSegment   = 255
	maxUserAgent = 512
	maxTarget    = 256
	maxDetail    = 4096
)

func badf(format string, args ...any) *Error { return Errorf(CodeBadRequest, format, args...) }

// ValidActor reports whether s is an acceptable actor string.
func ValidActor(s string) bool { return actorRe.MatchString(s) }

// ValidID reports whether s is a valid mirror / instant-mirror id.
func ValidID(s string) bool { return idRe.MatchString(s) }

// ValidUserName reports whether s is a valid panel user name.
func ValidUserName(s string) bool { return userNameRe.MatchString(s) }

// ValidTokenHash reports whether s is a lowercase hex sha256.
func ValidTokenHash(s string) bool { return tokenHashRe.MatchString(s) }

func validIP(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// ValidPurgePath reports whether p is "" (whole mirror) or a relative path
// accepted by the old system's safe_target: no leading "/", no empty, "." or
// ".." segments, no ".od-tmp-" segments, no control characters, no
// surrounding whitespace, segments ≤255 bytes and total ≤1024 bytes.
func ValidPurgePath(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > maxPurgePath || !utf8.ValidString(p) || p != strings.TrimSpace(p) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".od-tmp-") || len(seg) > maxSegment {
			return false
		}
		if hasControl(seg) {
			return false
		}
	}
	return true
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
	}
	return false
}

// printable is free text without control characters (newlines included).
func printable(s string, max int) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	return !hasControl(s)
}

// validPassword accepts any UTF-8 without NUL up to maxPassword bytes; the
// strength policy belongs to the agent.
func validPassword(s string) bool {
	return s != "" && len(s) <= maxPassword && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func validRole(s string) bool { return s == RoleViewer || s == RoleOperator || s == RoleAdmin }

func validateCaller(c Caller, mutating bool) error {
	if c.Actor == "" {
		if mutating {
			return badf("missing %s header", HeaderActor)
		}
	} else if !ValidActor(c.Actor) {
		return badf("invalid actor (must match %s)", actorRe)
	}
	if c.IP != "" && !validIP(c.IP) {
		return badf("invalid %s header", HeaderClientIP)
	}
	return nil
}

func (r PurgeRequest) validate() error {
	if !ValidPurgePath(r.Path) {
		return badf("invalid path %q", r.Path)
	}
	return nil
}

func (r CreateUserRequest) validate() error {
	switch {
	case !ValidUserName(r.Name):
		return badf("invalid user name (must match %s)", userNameRe)
	case !validRole(r.Role):
		return badf("invalid role %q", r.Role)
	case !validPassword(r.Password):
		return badf("invalid password (1..%d bytes, no NUL)", maxPassword)
	}
	return nil
}

func (r SetPasswordRequest) validate() error {
	if !validPassword(r.Password) {
		return badf("invalid password (1..%d bytes, no NUL)", maxPassword)
	}
	return nil
}

func (r CreateSessionRequest) validate() error {
	switch {
	case !ValidTokenHash(r.TokenHash):
		return badf("invalid token_hash (64 lowercase hex)")
	case r.UserID <= 0:
		return badf("invalid user_id")
	case !csrfRe.MatchString(r.CSRF):
		return badf("invalid csrf token")
	case r.IP != "" && !validIP(r.IP):
		return badf("invalid ip")
	case !printable(r.UserAgent, maxUserAgent):
		return badf("invalid user_agent")
	}
	return nil
}

func (r LoginRequest) validate() error {
	switch {
	case !ValidUserName(r.Name):
		// Don't echo the name: it may be a mistyped password.
		return badf("invalid user name")
	case !validPassword(r.Password):
		return badf("invalid password")
	case r.TOTP != "" && !totpRe.MatchString(r.TOTP):
		return badf("invalid totp code")
	case !validIP(r.IP):
		return badf("invalid ip")
	}
	return nil
}

func (r LoginAttemptRequest) validate() error {
	if !validIP(r.IP) {
		return badf("invalid ip")
	}
	return nil
}

func (r AuditRequest) validate() error {
	switch {
	case !actionRe.MatchString(r.Action):
		return badf("invalid action (must match %s)", actionRe)
	case !printable(r.Target, maxTarget):
		return badf("invalid target")
	case len(r.Detail) > maxDetail || !utf8.ValidString(r.Detail) || strings.ContainsFunc(r.Detail, isBadDetailRune):
		return badf("invalid detail")
	}
	return nil
}

// Detail may contain newlines and tabs but no other control characters.
func isBadDetailRune(r rune) bool {
	return r != '\n' && r != '\t' && unicode.IsControl(r)
}
