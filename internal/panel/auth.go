package panel

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"image/png"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Cookie names. The __Host- prefix pins them to this host, path / and HTTPS.
const (
	sessionCookie   = "__Host-mirrord_session"
	loginCSRFCookie = "__Host-mirrord_login"
	enrollCookie    = "__Host-mirrord_enroll"
	flashCookie     = "__Host-mirrord_flash"
)

// pollHeader marks background requests (dashboard polling) that must not
// extend the session's idle timer.
const pollHeader = "X-Mirrord-Poll"

const (
	enrollTTL         = 10 * time.Minute
	enrollMaxAttempts = 5
	enrollMaxTickets  = 256
)

type role int

const (
	roleNone role = iota
	roleViewer
	roleOperator
	roleAdmin
)

func roleOf(s string) role {
	switch s {
	case store.RoleViewer:
		return roleViewer
	case store.RoleOperator:
		return roleOperator
	case store.RoleAdmin:
		return roleAdmin
	}
	return roleNone
}

// identity is the authenticated user of a request.
type identity struct {
	user store.User
	sess store.Session
	hash string
}

type identityKey struct{}

func identityFrom(ctx context.Context) *identity {
	id, _ := ctx.Value(identityKey{}).(*identity)
	return id
}

// tokenRe matches tokens made by randomToken (32 bytes, base64url).
var tokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("panel: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func constEq(a, b string) bool {
	return a != "" && len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(maxAge / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func isBackground(r *http.Request) bool {
	return r.Header.Get(pollHeader) == "1" || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

// sessionValid applies the panel-side checks: active user, absolute and idle
// expiry, and TOTP for admins.
func sessionValid(sess store.Session, u store.User, now time.Time) bool {
	n := now.Unix()
	switch {
	case !u.Active, n >= sess.ExpiresAt, n-sess.LastSeenAt >= int64(SessionIdle/time.Second):
		return false
	case u.Role == store.RoleAdmin && u.TOTPSecret == "":
		return false
	}
	return roleOf(u.Role) != roleNone
}

// authenticate resolves the session cookie (if any) into an identity.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		ck, err := r.Cookie(sessionCookie)
		if err != nil || !tokenRe.MatchString(ck.Value) {
			next.ServeHTTP(w, r)
			return
		}
		hash := hashToken(ck.Value)
		sess, u, err := s.st.GetSession(r.Context(), hash)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("panel: read session", "err", err)
			s.renderError(w, r, http.StatusServiceUnavailable, "err.db")
			return
		}
		now := s.now()
		if err != nil || !sessionValid(sess, u, now) {
			clearCookie(w, sessionCookie)
			next.ServeHTTP(w, r)
			return
		}
		if !isBackground(r) && now.Unix()-sess.LastSeenAt >= int64(touchEvery/time.Second) {
			ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
			err := s.agent.TouchSession(ctx, agentapi.Caller{Actor: "panel:" + u.Name, IP: s.clientIP(r)}, hash)
			cancel()
			if errors.Is(err, agentapi.ErrNotFound) {
				clearCookie(w, sessionCookie)
				next.ServeHTTP(w, r)
				return
			}
			if err != nil {
				s.log.Warn("panel: touch session", "err", err)
			}
		}
		id := &identity{user: u, sess: sess, hash: hash}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

// require refuses requests without a session of at least role min, and POSTs
// without the session's CSRF token.
func (s *Server) require(min role) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := identityFrom(r.Context())
			if id == nil {
				if r.Method == http.MethodGet && !isBackground(r) {
					http.Redirect(w, r, "/login?next="+urlQueryEscape(safeNext(r.URL.RequestURI())), http.StatusSeeOther)
					return
				}
				s.renderError(w, r, http.StatusUnauthorized, "err.unauthorized")
				return
			}
			if roleOf(id.user.Role) < min {
				s.renderError(w, r, http.StatusForbidden, "err.forbidden")
				return
			}
			if r.Method == http.MethodPost && !constEq(r.PostFormValue("csrf"), id.sess.CSRF) {
				s.log.Warn("panel: csrf token mismatch", "user", id.user.Name, "path", r.URL.Path)
				s.renderError(w, r, http.StatusForbidden, "err.csrf")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// caller is the agent caller for the request's user.
func (s *Server) caller(r *http.Request) agentapi.Caller {
	c := agentapi.Caller{Actor: "panel", IP: s.clientIP(r)}
	if id := identityFrom(r.Context()); id != nil {
		c.Actor = "panel:" + id.user.Name
	}
	return c
}

// ---- login ----

// loginView is the login form's state.
type loginView struct {
	Next     string
	CSRF     string
	Name     string
	ErrorKey string
	NeedTOTP bool
}

func (s *Server) loginCSRF(w http.ResponseWriter, r *http.Request) string {
	if ck, err := r.Cookie(loginCSRFCookie); err == nil && tokenRe.MatchString(ck.Value) {
		return ck.Value
	}
	tok := randomToken(32)
	setCookie(w, loginCSRFCookie, tok, time.Hour)
	return tok
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if identityFrom(r.Context()) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	v := loginView{Next: next, CSRF: s.loginCSRF(w, r)}
	if k := r.URL.Query().Get("e"); k == "enroll_expired" {
		v.ErrorKey = "login.enroll_expired"
	}
	s.render(w, r, http.StatusOK, loginPage(s.newCtx(w, r, ""), v))
}

var totpCodeRe = regexp.MustCompile(`^[0-9]{6}$`)

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	v := loginView{
		Next: safeNext(r.PostFormValue("next")),
		Name: strings.TrimSpace(r.PostFormValue("name")),
	}
	pw, code := r.PostFormValue("password"), strings.TrimSpace(r.PostFormValue("totp"))
	fail := func(status int, key string, record bool) {
		if record {
			ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
			if err := s.agent.RecordLoginAttempt(ctx, agentapi.Caller{Actor: "panel", IP: ip}, agentapi.LoginAttemptRequest{IP: ip}); err != nil {
				s.log.Warn("panel: record login attempt", "err", err)
			}
			cancel()
		}
		if !agentapi.ValidUserName(v.Name) {
			v.Name = ""
		}
		v.ErrorKey = key
		v.CSRF = s.loginCSRF(w, r)
		s.render(w, r, status, loginPage(s.newCtx(w, r, ""), v))
	}
	ck, err := r.Cookie(loginCSRFCookie)
	if err != nil || !constEq(ck.Value, r.PostFormValue("csrf")) {
		fail(http.StatusForbidden, "err.csrf", true)
		return
	}
	if !agentapi.ValidUserName(v.Name) || pw == "" || len(pw) > 1024 || !utf8.ValidString(pw) ||
		(code != "" && !totpCodeRe.MatchString(code)) {
		fail(http.StatusUnauthorized, "login.invalid", true)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := s.agent.ValidateLogin(ctx, agentapi.Caller{Actor: "panel", IP: ip},
		agentapi.LoginRequest{Name: v.Name, Password: pw, TOTP: code, IP: ip})
	switch {
	case err == nil:
	case errors.Is(err, agentapi.ErrTOTPRequired):
		v.NeedTOTP = true
		fail(http.StatusUnauthorized, "login.totp_required", false)
		return
	case errors.Is(err, agentapi.ErrInvalidCredentials), errors.Is(err, agentapi.ErrLocked), errors.Is(err, agentapi.ErrBadRequest):
		v.NeedTOTP = code != ""
		fail(http.StatusUnauthorized, "login.invalid", false)
		return
	case errors.Is(err, agentapi.ErrRateLimited):
		fail(http.StatusTooManyRequests, "login.rate_limited", false)
		return
	default:
		s.log.Error("panel: validate login", "err", err)
		fail(http.StatusServiceUnavailable, "err.agent", false)
		return
	}
	clearCookie(w, loginCSRFCookie)
	if res.TOTPEnrollmentRequired {
		if err := s.startEnroll(w, res.User, res.EnrollmentNonce, v.Next); err != nil {
			s.log.Error("panel: totp enrolment", "err", err)
			s.renderError(w, r, http.StatusInternalServerError, "err.internal")
			return
		}
		http.Redirect(w, r, "/login/totp", http.StatusSeeOther)
		return
	}
	if err := s.startSession(w, r, res.User); err != nil {
		s.log.Error("panel: create session", "err", err)
		s.renderError(w, r, http.StatusServiceUnavailable, "err.agent")
		return
	}
	http.Redirect(w, r, v.Next, http.StatusSeeOther)
}

// cleanUA makes a User-Agent acceptable to the agent (printable, ≤512 bytes).
func cleanUA(ua string) string {
	ua = strings.ToValidUTF8(ua, "")
	ua = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, ua)
	for len(ua) > 512 {
		_, n := utf8.DecodeLastRuneInString(ua)
		ua = ua[:len(ua)-n]
	}
	return ua
}

// startSession creates a session in the agent and sets the cookie.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u agentapi.UserInfo) error {
	tok := randomToken(32)
	ip := s.clientIP(r)
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout*3)
	defer cancel()
	_, err := s.agent.CreateSession(ctx, agentapi.Caller{Actor: "panel:" + u.Name, IP: ip}, agentapi.CreateSessionRequest{
		TokenHash: hashToken(tok), UserID: u.ID, CSRF: randomToken(24), IP: ip, UserAgent: cleanUA(r.UserAgent()),
	})
	if err != nil {
		return err
	}
	setCookie(w, sessionCookie, tok, SessionLifetime)
	return nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	id := identityFrom(r.Context())
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	if err := s.agent.DeleteSession(ctx, s.caller(r), id.hash); err != nil && !errors.Is(err, agentapi.ErrNotFound) {
		s.log.Warn("panel: logout", "err", err)
	}
	clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- TOTP enrolment (admins without a secret) ----

// enrollTicket is the state between a successful password check of an
// admin without TOTP and the verified enrolment. No session exists yet.
type enrollTicket struct {
	user     agentapi.UserInfo
	nonce    string // the agent's single-use enrolment ticket (LoginResponse)
	key      *otp.Key
	csrf     string
	next     string
	expires  time.Time
	attempts int
}

func (s *Server) startEnroll(w http.ResponseWriter, u agentapi.UserInfo, nonce, next string) error {
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "mirrord", AccountName: u.Name, SecretSize: 20})
	if err != nil {
		return err
	}
	tok := randomToken(32)
	now := s.now()
	s.enrollMu.Lock()
	for k, t := range s.enroll {
		if now.After(t.expires) || t.user.ID == u.ID {
			delete(s.enroll, k)
		}
	}
	if len(s.enroll) >= enrollMaxTickets {
		s.enrollMu.Unlock()
		return errors.New("too many pending enrolments")
	}
	s.enroll[hashToken(tok)] = &enrollTicket{user: u, nonce: nonce, key: key, csrf: randomToken(24), next: next, expires: now.Add(enrollTTL)}
	s.enrollMu.Unlock()
	setCookie(w, enrollCookie, tok, enrollTTL)
	return nil
}

// ticket returns the request's live enrolment ticket (a copy) and its map key.
func (s *Server) ticket(r *http.Request) (enrollTicket, string, bool) {
	ck, err := r.Cookie(enrollCookie)
	if err != nil || !tokenRe.MatchString(ck.Value) {
		return enrollTicket{}, "", false
	}
	k := hashToken(ck.Value)
	s.enrollMu.Lock()
	defer s.enrollMu.Unlock()
	t, ok := s.enroll[k]
	if !ok {
		return enrollTicket{}, "", false
	}
	if s.now().After(t.expires) {
		delete(s.enroll, k)
		return enrollTicket{}, "", false
	}
	return *t, k, true
}

func (s *Server) dropTicket(w http.ResponseWriter, k string) {
	s.enrollMu.Lock()
	delete(s.enroll, k)
	s.enrollMu.Unlock()
	clearCookie(w, enrollCookie)
}

// enrollView is the enrolment page's state.
type enrollView struct {
	User     string
	Secret   string // grouped for reading
	URI      string
	CSRF     string
	ErrorKey string
}

func groupSecret(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *Server) enrollPageFor(t enrollTicket, errKey string) enrollView {
	return enrollView{User: t.user.Name, Secret: groupSecret(t.key.Secret()), URI: t.key.URL(), CSRF: t.csrf, ErrorKey: errKey}
}

func (s *Server) handleEnrollForm(w http.ResponseWriter, r *http.Request) {
	t, _, ok := s.ticket(r)
	if !ok {
		http.Redirect(w, r, "/login?e=enroll_expired", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, enrollPage(s.newCtx(w, r, ""), s.enrollPageFor(t, "")))
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	t, k, ok := s.ticket(r)
	if !ok {
		http.Redirect(w, r, "/login?e=enroll_expired", http.StatusSeeOther)
		return
	}
	if !constEq(r.PostFormValue("csrf"), t.csrf) {
		s.renderError(w, r, http.StatusForbidden, "err.csrf")
		return
	}
	code := strings.TrimSpace(r.PostFormValue("code"))
	again := func(status int, key string) {
		s.enrollMu.Lock()
		cur := s.enroll[k]
		if cur != nil {
			cur.attempts++
			if cur.attempts >= enrollMaxAttempts {
				delete(s.enroll, k)
				cur = nil
			}
		}
		s.enrollMu.Unlock()
		if cur == nil {
			clearCookie(w, enrollCookie)
			http.Redirect(w, r, "/login?e=enroll_expired", http.StatusSeeOther)
			return
		}
		s.render(w, r, status, enrollPage(s.newCtx(w, r, ""), s.enrollPageFor(t, key)))
	}
	if !totpCodeRe.MatchString(code) {
		again(http.StatusUnauthorized, "enroll.bad_code")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout*3)
	defer cancel()
	c := agentapi.Caller{Actor: "panel:" + t.user.Name, IP: s.clientIP(r)}
	err := s.agent.EnrollTOTP(ctx, c, t.user.Name, agentapi.EnrollTOTPRequest{Secret: t.key.Secret(), Code: code, Nonce: t.nonce})
	switch {
	case err == nil:
	case errors.Is(err, agentapi.ErrInvalidCredentials):
		again(http.StatusUnauthorized, "enroll.bad_code")
		return
	case errors.Is(err, agentapi.ErrConflict), errors.Is(err, agentapi.ErrNotFound):
		s.dropTicket(w, k)
		http.Redirect(w, r, "/login?e=enroll_expired", http.StatusSeeOther)
		return
	default:
		s.log.Error("panel: enrol totp", "err", err)
		s.render(w, r, http.StatusServiceUnavailable, enrollPage(s.newCtx(w, r, ""), s.enrollPageFor(t, "err.agent")))
		return
	}
	s.dropTicket(w, k)
	if err := s.startSession(w, r, t.user); err != nil {
		s.log.Error("panel: create session", "err", err)
		s.renderError(w, r, http.StatusServiceUnavailable, "err.agent")
		return
	}
	http.Redirect(w, r, t.next, http.StatusSeeOther)
}

// handleEnrollQR serves the otpauth URI as a QR code (rendered by
// pquerna/otp, no extra dependency).
func (s *Server) handleEnrollQR(w http.ResponseWriter, r *http.Request) {
	t, _, ok := s.ticket(r)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "err.not_found")
		return
	}
	img, err := t.key.Image(240, 240)
	if err != nil {
		s.renderError(w, r, http.StatusInternalServerError, "err.internal")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_ = png.Encode(w, img)
}
