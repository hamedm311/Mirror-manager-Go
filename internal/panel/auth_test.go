package panel

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func TestLoginFlow(t *testing.T) {
	h := newHarness(t)
	h.addUser("vera", store.RoleViewer, "vera-password", false)
	b := h.browser()

	// Anonymous: redirected to the login page with next.
	r := b.get("/mirrors?q=m1")
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/login?next="+url.QueryEscape("/mirrors?q=m1") {
		t.Fatalf("anonymous: %d %q", r.code, r.hdr.Get("Location"))
	}
	page := b.get("/login?next=/mirrors")
	if page.code != http.StatusOK || b.cookies[loginCSRFCookie] == "" {
		t.Fatalf("login form: %d cookies=%v", page.code, b.cookies)
	}
	tok := csrfOf(t, page.body)

	// Missing/wrong login CSRF: refused and counted against the IP.
	r = b.post("/login", url.Values{"csrf": {"wrong"}, "name": {"vera"}, "password": {"vera-password"}})
	if r.code != http.StatusForbidden || !h.agent.hasCall("RecordLoginAttempt 203.0.113.7") || h.agent.hasCall("ValidateLogin") {
		t.Fatalf("bad csrf: %d %v", r.code, h.agent.callLog())
	}
	tok = csrfOf(t, r.body)

	// Wrong password: generic message, name kept, password never echoed.
	r = b.post("/login", url.Values{"csrf": {tok}, "name": {"vera"}, "password": {"nope-<pw>"}, "next": {"/mirrors"}})
	if r.code != http.StatusUnauthorized || !strings.Contains(r.body, h.srv.i18n["fa"].T("login.invalid")) ||
		strings.Contains(r.body, "nope-") || !strings.Contains(r.body, `value="vera"`) {
		t.Fatalf("wrong password: %d\n%s", r.code, r.body)
	}
	if !h.agent.hasCall("ValidateLogin panel vera 203.0.113.7") {
		t.Errorf("agent not asked with client ip: %v", h.agent.callLog())
	}

	// Invalid user name never reaches the agent but counts as an attempt.
	h.agent.reset()
	r = b.post("/login", url.Values{"csrf": {tok}, "name": {"../root"}, "password": {"x"}})
	if r.code != http.StatusUnauthorized || h.agent.hasCall("ValidateLogin") || !h.agent.hasCall("RecordLoginAttempt") {
		t.Fatalf("bad name: %d %v", r.code, h.agent.callLog())
	}

	// Success: session cookie (token only; DB has its sha256), redirect to next.
	r = b.post("/login", url.Values{"csrf": {tok}, "name": {"vera"}, "password": {"vera-password"}, "next": {"/mirrors"}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/mirrors" {
		t.Fatalf("login: %d %q", r.code, r.hdr.Get("Location"))
	}
	var sc *http.Cookie
	for _, c := range (&http.Response{Header: r.hdr}).Cookies() {
		if c.Name == sessionCookie {
			sc = c
		}
	}
	if sc == nil || !sc.Secure || !sc.HttpOnly || sc.SameSite != http.SameSiteStrictMode || sc.Path != "/" {
		t.Fatalf("session cookie attributes: %+v", sc)
	}
	if _, _, err := h.ro.GetSession(context.Background(), hashToken(sc.Value)); err != nil {
		t.Fatalf("session not stored by hash: %v", err)
	}
	if _, _, err := h.ro.GetSession(context.Background(), sc.Value); err == nil {
		t.Fatal("raw token stored")
	}
	dash := b.get("/")
	if dash.code != http.StatusOK || !strings.Contains(dash.body, "vera") {
		t.Fatalf("dashboard: %d", dash.code)
	}
	// Logged-in user visiting /login goes to next.
	if r := b.get("/login?next=/queue"); r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/queue" {
		t.Errorf("login while logged in: %d %q", r.code, r.hdr.Get("Location"))
	}

	// Logout needs the CSRF token and deletes the session in the agent.
	if r := b.post("/logout", url.Values{}); r.code != http.StatusForbidden {
		t.Errorf("logout without csrf: %d", r.code)
	}
	r = b.post("/logout", url.Values{"csrf": {csrfOf(t, dash.body)}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/login" || b.cookies[sessionCookie] != "" {
		t.Fatalf("logout: %d %q", r.code, r.hdr.Get("Location"))
	}
	if _, _, err := h.ro.GetSession(context.Background(), hashToken(sc.Value)); err == nil {
		t.Error("session survived logout")
	}
	// The old token is useless.
	b.cookies[sessionCookie] = sc.Value
	if r := b.get("/"); r.code != http.StatusSeeOther {
		t.Errorf("old token after logout: %d", r.code)
	}
}

func TestAdminMustUseTOTP(t *testing.T) {
	h := newHarness(t)
	_, secret := h.addUser("ada", store.RoleAdmin, "ada-password", true)
	b := h.browser()
	tok := csrfOf(t, b.get("/login").body)
	r := b.post("/login", url.Values{"csrf": {tok}, "name": {"ada"}, "password": {"ada-password"}})
	if r.code != http.StatusUnauthorized || !strings.Contains(r.body, h.srv.i18n["fa"].T("login.totp_required")) ||
		!regexp.MustCompile(`name="totp"[^>]*required`).MatchString(r.body) || b.cookies[sessionCookie] != "" {
		t.Fatalf("no code: %d", r.code)
	}
	tok = csrfOf(t, r.body)
	r = b.post("/login", url.Values{"csrf": {tok}, "name": {"ada"}, "password": {"ada-password"}, "totp": {h.code(secret)}})
	if r.code != http.StatusSeeOther || b.cookies[sessionCookie] == "" {
		t.Fatalf("with code: %d", r.code)
	}
	if r := b.get("/users"); r.code != http.StatusOK {
		t.Errorf("admin page: %d", r.code)
	}
}

func TestAdminTOTPEnrolment(t *testing.T) {
	h := newHarness(t)
	h.addUser("root", store.RoleAdmin, "root-password", false)
	b := h.browser()
	tok := csrfOf(t, b.get("/login").body)
	r := b.post("/login", url.Values{"csrf": {tok}, "name": {"root"}, "password": {"root-password"}, "next": {"/users"}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/login/totp" {
		t.Fatalf("enrolment redirect: %d %q", r.code, r.hdr.Get("Location"))
	}
	if b.cookies[sessionCookie] != "" || h.agent.hasCall("CreateSession") {
		t.Fatal("session created before TOTP enrolment")
	}
	// Without a session the admin pages stay closed.
	if r := b.get("/users"); r.code != http.StatusSeeOther {
		t.Errorf("users before enrolment: %d", r.code)
	}
	page := b.get("/login/totp")
	if page.code != http.StatusOK {
		t.Fatalf("enrol page: %d", page.code)
	}
	m := regexp.MustCompile(`otpauth://totp/[^"<]*secret=([A-Z2-7]+)`).FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("no otpauth URI on the page:\n%s", page.body)
	}
	secret := m[1]
	if !strings.Contains(page.body, groupSecret(secret)) {
		t.Error("manual secret not shown")
	}
	if qr := b.get("/login/totp/qr.png"); qr.code != http.StatusOK || qr.hdr.Get("Content-Type") != "image/png" || !strings.HasPrefix(qr.body, "\x89PNG") {
		t.Errorf("qr: %d %q", qr.code, qr.hdr.Get("Content-Type"))
	}
	etok := csrfOf(t, page.body)
	// CSRF and wrong code are refused.
	if r := b.post("/login/totp", url.Values{"csrf": {"x"}, "code": {h.code(secret)}}); r.code != http.StatusForbidden {
		t.Errorf("enrol without csrf: %d", r.code)
	}
	wrong := "000000"
	if h.code(secret) == wrong {
		wrong = "111111"
	}
	if r := b.post("/login/totp", url.Values{"csrf": {etok}, "code": {wrong}}); r.code != http.StatusUnauthorized {
		t.Errorf("wrong code: %d", r.code)
	}
	r = b.post("/login/totp", url.Values{"csrf": {etok}, "code": {h.code(secret)}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/users" || b.cookies[sessionCookie] == "" {
		t.Fatalf("enrol: %d %q", r.code, r.hdr.Get("Location"))
	}
	u, _ := h.ro.GetUserByName(context.Background(), "root")
	if u.TOTPSecret != secret {
		t.Error("secret not stored via agent")
	}
	if r := b.get("/users"); r.code != http.StatusOK {
		t.Errorf("users after enrolment: %d", r.code)
	}
	// The ticket is gone.
	if r := b.get("/login/totp"); r.code != http.StatusSeeOther {
		t.Errorf("ticket reusable: %d", r.code)
	}
}

func TestEnrolmentAttemptsAndExpiry(t *testing.T) {
	h := newHarness(t)
	h.addUser("root", store.RoleAdmin, "root-password", false)
	start := func() (*browser, string) {
		b := h.browser()
		tok := csrfOf(t, b.get("/login").body)
		b.post("/login", url.Values{"csrf": {tok}, "name": {"root"}, "password": {"root-password"}})
		return b, csrfOf(t, b.get("/login/totp").body)
	}
	b, etok := start()
	for i := range enrollMaxAttempts {
		r := b.post("/login/totp", url.Values{"csrf": {etok}, "code": {"abc"}})
		if i < enrollMaxAttempts-1 && r.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, r.code)
		}
		if i == enrollMaxAttempts-1 && (r.code != http.StatusSeeOther || !strings.Contains(r.hdr.Get("Location"), "enroll_expired")) {
			t.Fatalf("last attempt: %d %q", r.code, r.hdr.Get("Location"))
		}
	}
	b, _ = start()
	h.advance(enrollTTL + time.Second)
	if r := b.get("/login/totp"); r.code != http.StatusSeeOther {
		t.Errorf("expired ticket: %d", r.code)
	}
}

func TestAdminWithoutTOTPSessionRejected(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("olga", store.RoleOperator)
	// Promoted to admin without TOTP (e.g. directly in the DB): the
	// existing session no longer authenticates.
	u, _ := h.rw.GetUserByName(context.Background(), "olga")
	must(t, h.rw.SetRole(context.Background(), u.ID, store.RoleAdmin))
	if r := b.get("/"); r.code != http.StatusSeeOther {
		t.Errorf("admin session without totp: %d", r.code)
	}
}

func TestIdleAndAbsoluteTimeout(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("vera", store.RoleViewer)

	// Background polling does not extend the session.
	h.advance(20 * time.Minute)
	h.agent.reset()
	if r := b.do(http.MethodGet, "/partials/dashboard", nil, map[string]string{pollHeader: "1"}); r.code != http.StatusOK {
		t.Fatalf("poll: %d", r.code)
	}
	if h.agent.hasCall("TouchSession") {
		t.Error("polling touched the session")
	}
	h.advance(11 * time.Minute)
	if r := b.do(http.MethodGet, "/partials/dashboard", nil, map[string]string{pollHeader: "1"}); r.code != http.StatusUnauthorized {
		t.Fatalf("poll after idle timeout: %d", r.code)
	}
	if r := b.get("/"); r.code != http.StatusSeeOther {
		t.Fatalf("after idle timeout: %d", r.code)
	}

	// Activity keeps it alive, but not past the absolute 12 h.
	b, _ = h.loginAs("vic", store.RoleViewer)
	for range 12*60/20 - 1 {
		h.advance(20 * time.Minute)
		if r := b.get("/"); r.code != http.StatusOK {
			t.Fatalf("active session expired early at %v: %d", h.clock(), r.code)
		}
	}
	h.advance(20 * time.Minute)
	if r := b.get("/"); r.code != http.StatusSeeOther {
		t.Fatalf("absolute timeout not enforced: %d", r.code)
	}
}

func TestCSRFRejection(t *testing.T) {
	h := newHarness(t)
	b, csrf := h.loginAs("olga", store.RoleOperator)
	tests := []struct {
		name string
		form url.Values
		hdr  map[string]string
		code int
	}{
		{"no token", url.Values{}, nil, http.StatusForbidden},
		{"wrong token", url.Values{"csrf": {csrf + "x"}}, nil, http.StatusForbidden},
		{"other session's token", url.Values{"csrf": {randomToken(24)}}, nil, http.StatusForbidden},
		{"cross-site", url.Values{"csrf": {csrf}}, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"valid", url.Values{"csrf": {csrf}}, map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusSeeOther},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h.agent.reset()
			r := b.do(http.MethodPost, "/mirrors/m1/run", tc.form, tc.hdr)
			if r.code != tc.code {
				t.Fatalf("code %d, want %d", r.code, tc.code)
			}
			if called := h.agent.hasCall("Run panel:olga m1"); called != (tc.code == http.StatusSeeOther) {
				t.Errorf("agent called=%v: %v", called, h.agent.callLog())
			}
		})
	}
}

func TestSafeNext(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", "/"},
		{"/", "/"},
		{"/mirrors?q=a", "/mirrors?q=a"},
		{"//evil.example/x", "/"},
		{"/\\evil.example", "/"},
		{"\\\\evil", "/"},
		{"https://evil.example/", "/"},
		{"javascript:alert(1)", "/"},
		{"/a\\b", "/"},
		{"/a\nb", "/"},
		{"/login", "/"},
		{"/login/totp", "/"},
		{"/logout", "/"},
		{"mirrors", "/"},
		{"/%2F%2Fevil", "/"},
		{"/" + strings.Repeat("a", 2000), "/"},
	}
	for _, tc := range tests {
		if got := safeNext(tc.in); got != tc.want {
			t.Errorf("safeNext(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// Through the login form.
	h := newHarness(t)
	h.addUser("vera", store.RoleViewer, "vera-password", false)
	b := h.browser()
	tok := csrfOf(t, b.get("/login?next=//evil.example").body)
	r := b.post("/login", url.Values{"csrf": {tok}, "name": {"vera"}, "password": {"vera-password"}, "next": {"//evil.example"}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/" {
		t.Errorf("open redirect: %q", r.hdr.Get("Location"))
	}
	if r := b.get("/lang/en?next=https://evil.example"); r.hdr.Get("Location") != "/" || b.cookies[langCookie] != "en" {
		t.Errorf("lang toggle: %q %v", r.hdr.Get("Location"), b.cookies)
	}
}
