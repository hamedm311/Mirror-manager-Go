package panel

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// allPages are every GET page of the panel with the minimum role.
var allPages = []struct {
	path string
	min  role
}{
	{"/", roleViewer},
	{"/partials/dashboard", roleViewer},
	{"/mirrors", roleViewer},
	{"/mirrors?q=one&health=healthy&category=debian&volume=v1&state=enabled", roleViewer},
	{"/mirrors/m1", roleViewer},
	{"/mirrors/m2?before=5", roleViewer},
	{"/runs/1", roleViewer},
	{"/runs/2", roleViewer},
	{"/queue", roleViewer},
	{"/partials/queue", roleViewer},
	{"/volumes", roleViewer},
	{"/instant", roleViewer},
	{"/instant/od1", roleViewer},
	{"/instant/od1/browse", roleViewer},
	{"/instant/od1/browse?path=pool/main", roleViewer},
	{"/instant/od1/browse?path=pool/main/a.deb", roleViewer},
	{"/notifications", roleViewer},
	{"/notifications?unread=1", roleViewer},
	{"/config", roleOperator},
	{"/users", roleAdmin},
	{"/audit", roleAdmin},
	{"/audit?actor=ctl:root&offset=0", roleAdmin},
}

func checkHeaders(t *testing.T, path string, r resp) {
	t.Helper()
	csp := r.hdr.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "unsafe-inline") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("%s: CSP %q", path, csp)
	}
	for k, v := range map[string]string{"X-Frame-Options": "DENY", "Referrer-Policy": "same-origin", "X-Content-Type-Options": "nosniff"} {
		if r.hdr.Get(k) != v {
			t.Errorf("%s: %s = %q", path, k, r.hdr.Get(k))
		}
	}
}

func TestEveryPageRendersForAdmin(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("ada", store.RoleAdmin)
	var missing []string
	for _, c := range h.srv.i18n {
		c.onMissing = func(k string) { missing = append(missing, k) }
	}
	for _, lang := range []string{"fa", "en"} {
		b.cookies[langCookie] = lang
		for _, p := range allPages {
			t.Run(lang+p.path, func(t *testing.T) {
				r := b.get(p.path)
				if r.code != http.StatusOK {
					t.Fatalf("status %d\n%s", r.code, r.body)
				}
				checkHeaders(t, p.path, r)
				if len(missing) > 0 {
					t.Errorf("missing i18n keys %q", missing)
					missing = nil
				}
				// No inline script or style anywhere (CSP would block it).
				if regexp.MustCompile(`<script>|<script [^>]*>[^<]|style=|<style|\son[a-z]+=`).MatchString(r.body) {
					t.Errorf("inline script/style in page")
				}
				// Data from the DB is escaped.
				if strings.Contains(r.body, "<script>alert") || strings.Contains(r.body, "<stale>") || strings.Contains(r.body, "<Two>") {
					t.Errorf("unescaped data in page")
				}
				if !strings.HasPrefix(p.path, "/partials/") {
					dir := `dir="rtl"`
					if lang == "en" {
						dir = `dir="ltr"`
					}
					if !strings.Contains(r.body, `<html lang="`+lang+`" `+dir) {
						t.Errorf("html lang/dir wrong")
					}
				}
			})
		}
	}
}

func TestRoleEnforcement(t *testing.T) {
	h := newHarness(t)
	viewer, vcsrf := h.loginAs("vera", store.RoleViewer)
	operator, ocsrf := h.loginAs("olga", store.RoleOperator)
	admin, acsrf := h.loginAs("ada", store.RoleAdmin)
	users := map[role]*browser{roleViewer: viewer, roleOperator: operator, roleAdmin: admin}
	csrfs := map[role]string{roleViewer: vcsrf, roleOperator: ocsrf, roleAdmin: acsrf}

	for r, b := range users {
		for _, p := range allPages {
			got := b.get(p.path)
			want := http.StatusOK
			if r < p.min {
				want = http.StatusForbidden
			}
			if got.code != want {
				t.Errorf("role %d GET %s: %d, want %d", r, p.path, got.code, want)
			}
		}
	}

	posts := []struct {
		path string
		form url.Values
		min  role
		call string
	}{
		{"/mirrors/m1/run", nil, roleOperator, "Run"},
		{"/mirrors/m1/stop", nil, roleOperator, "Stop"},
		{"/mirrors/m1/pause", nil, roleOperator, "Pause"},
		{"/mirrors/m1/resume", nil, roleOperator, "Resume"},
		{"/instant/od1/purge", url.Values{"path": {"pool/main/a.deb"}}, roleOperator, "Purge"},
		{"/notifications/read", url.Values{"all": {"1"}}, roleOperator, "MarkRead"},
		{"/config/reload", nil, roleAdmin, "Reload"},
		{"/users", url.Values{"name": {"newbie"}, "role": {"viewer"}, "password": {"long-enough-pw"}}, roleAdmin, "CreateUser"},
		{"/users/vera/role", url.Values{"role": {"operator"}}, roleAdmin, "SetRole"},
		{"/users/vera/password", url.Values{"password": {"long-enough-pw"}}, roleAdmin, "SetPassword"},
		{"/users/vera/revoke", nil, roleAdmin, "RevokeSessions"},
		{"/users/vera/totp-reset", nil, roleAdmin, "ResetTOTP"},
	}
	for _, p := range posts {
		for _, r := range []role{roleViewer, roleOperator, roleAdmin} {
			// newbie may already exist after the admin run.
			h.agent.reset()
			form := url.Values{"csrf": {csrfs[r]}}
			for k, v := range p.form {
				form[k] = v
			}
			got := users[r].post(p.path, form)
			allowed := r >= p.min
			if (got.code == http.StatusSeeOther) != allowed || (!allowed && got.code != http.StatusForbidden) {
				t.Errorf("role %d POST %s: %d", r, p.path, got.code)
			}
			if h.agent.hasCall(p.call) != allowed {
				t.Errorf("role %d POST %s: agent call %v", r, p.path, h.agent.callLog())
			}
		}
	}
}

func TestControlsHiddenByRole(t *testing.T) {
	h := newHarness(t)
	viewer, _ := h.loginAs("vera", store.RoleViewer)
	operator, _ := h.loginAs("olga", store.RoleOperator)
	admin, _ := h.loginAs("ada", store.RoleAdmin)
	tests := []struct {
		page, marker            string
		viewer, operator, admin bool
	}{
		{"/mirrors/m1", `action="/mirrors/m1/run"`, false, true, true},
		{"/mirrors/m1", `action="/mirrors/m1/pause"`, false, true, true},
		{"/runs/2", `action="/mirrors/m2/stop"`, false, true, true},
		{"/instant/od1", `action="/instant/od1/purge"`, false, true, true},
		{"/instant/od1/browse?path=pool/main", `action="/instant/od1/purge"`, false, true, true},
		{"/notifications", `action="/notifications/read"`, false, true, true},
		{"/", `href="/config"`, false, true, true},
		{"/", `href="/users"`, false, false, true},
		{"/", `href="/audit"`, false, false, true},
		{"/config", `action="/config/reload"`, false, false, true},
	}
	for _, tc := range tests {
		for name, b := range map[string]*browser{"viewer": viewer, "operator": operator, "admin": admin} {
			want := map[string]bool{"viewer": tc.viewer, "operator": tc.operator, "admin": tc.admin}[name]
			r := b.get(tc.page)
			if r.code == http.StatusForbidden {
				if want {
					t.Errorf("%s %s: 403", name, tc.page)
				}
				continue
			}
			if got := strings.Contains(r.body, tc.marker); got != want {
				t.Errorf("%s %s: %s present=%v, want %v", name, tc.page, tc.marker, got, want)
			}
		}
	}
}

func TestMirrorDetailAndFilters(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("vera", store.RoleViewer)
	r := b.get("/mirrors/m1")
	for _, want := range []string{"/usr/bin/rsync", "--exclude=*.tmp", "rsync://up.example/m1", "#1"} {
		if !strings.Contains(r.body, want) {
			t.Errorf("mirror page lacks %q", want)
		}
	}
	if r := b.get("/mirrors/nope"); r.code != http.StatusNotFound {
		t.Errorf("unknown mirror: %d", r.code)
	}
	if r := b.get("/runs/999"); r.code != http.StatusNotFound {
		t.Errorf("unknown run: %d", r.code)
	}
	tests := []struct {
		q      string
		m1, m2 bool
	}{
		{"", true, true},
		{"health=stale", false, true},
		{"q=one", true, false},
		{"category=rhel", false, true},
		{"state=disabled", false, true},
		{"state=active", false, true},
		{"volume=v1&health=healthy", true, false},
	}
	for _, tc := range tests {
		r := b.get("/mirrors?" + tc.q)
		if strings.Contains(r.body, `href="/mirrors/m1"`) != tc.m1 || strings.Contains(r.body, `href="/mirrors/m2"`) != tc.m2 {
			t.Errorf("filter %q: m1=%v m2=%v", tc.q, strings.Contains(r.body, `href="/mirrors/m1"`), strings.Contains(r.body, `href="/mirrors/m2"`))
		}
	}
}

func TestMirrorActionFlash(t *testing.T) {
	h := newHarness(t)
	b, csrf := h.loginAs("olga", store.RoleOperator)
	r := b.post("/mirrors/m1/pause", url.Values{"csrf": {csrf}})
	if r.code != http.StatusSeeOther || r.hdr.Get("Location") != "/mirrors/m1" {
		t.Fatalf("pause: %d", r.code)
	}
	page := b.get("/mirrors/m1")
	if !strings.Contains(page.body, h.srv.i18n["fa"].T("flash.paused")) || !strings.Contains(page.body, `action="/mirrors/m1/resume"`) {
		t.Error("flash or resume button missing after pause")
	}
	// Flash is one-shot.
	if strings.Contains(b.get("/mirrors/m1").body, h.srv.i18n["fa"].T("flash.paused")) {
		t.Error("flash shown twice")
	}
	if r := b.post("/mirrors/zzz/run", url.Values{"csrf": {csrf}}); r.code != http.StatusNotFound {
		t.Errorf("unknown mirror action: %d", r.code)
	}
	if r := b.post("/mirrors/m1/explode", url.Values{"csrf": {csrf}}); r.code != http.StatusNotFound {
		t.Errorf("unknown action: %d", r.code)
	}
}

func TestInstantPurgeConfirmation(t *testing.T) {
	h := newHarness(t)
	b, csrf := h.loginAs("olga", store.RoleOperator)
	tests := []struct {
		name string
		form url.Values
		call string // "" = agent not called
	}{
		{"all without confirm", url.Values{"all": {"1"}}, ""},
		{"all wrong confirm", url.Values{"all": {"1"}, "confirm": {"od2"}}, ""},
		{"all confirmed", url.Values{"all": {"1"}, "confirm": {"od1"}}, `Purge panel:olga od1 ""`},
		{"traversal", url.Values{"path": {"../etc/passwd"}}, ""},
		{"tmp file", url.Values{"path": {"pool/.od-tmp-1.part"}}, ""},
		{"empty path", url.Values{"path": {""}}, ""},
		{"path", url.Values{"path": {"pool/main/a.deb"}}, `Purge panel:olga od1 "pool/main/a.deb"`},
		{"leading slash trimmed", url.Values{"path": {"/pool/main"}}, `Purge panel:olga od1 "pool/main"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h.agent.reset()
			tc.form.Set("csrf", csrf)
			r := b.post("/instant/od1/purge", tc.form)
			if r.code != http.StatusSeeOther {
				t.Fatalf("status %d", r.code)
			}
			calls := h.agent.callLog()
			if tc.call == "" && len(calls) != 0 {
				t.Errorf("agent called: %v", calls)
			}
			if tc.call != "" && (len(calls) != 1 || calls[0] != tc.call) {
				t.Errorf("calls %v, want %q", calls, tc.call)
			}
		})
	}
	if r := b.post("/instant/nope/purge", url.Values{"csrf": {csrf}, "path": {"a"}}); r.code != http.StatusNotFound {
		t.Errorf("unknown instant mirror: %d", r.code)
	}
}

func TestCacheBrowser(t *testing.T) {
	h := newHarness(t)
	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644))
	must(t, os.Symlink(outside, filepath.Join(h.odRoot, "escape")))
	big := filepath.Join(h.odRoot, "big")
	must(t, os.MkdirAll(big, 0o755))
	for i := range browseMaxEntries + 20 {
		must(t, os.WriteFile(filepath.Join(big, fmt.Sprintf("f%04d", i)), nil, 0o644))
	}
	b, _ := h.loginAs("vera", store.RoleViewer)

	r := b.get("/instant/od1/browse")
	if r.code != http.StatusOK || !strings.Contains(r.body, "pool/") || strings.Contains(r.body, "secret.txt") {
		t.Fatalf("root listing: %d", r.code)
	}
	if !strings.Contains(r.body, "escape") || strings.Contains(r.body, `path=escape"`) {
		t.Error("symlink should be listed but not linked")
	}
	if !strings.Contains(r.body, "ü file+1.txt") {
		t.Error("non-ASCII name missing")
	}
	r = b.get("/instant/od1/browse?path=pool/main")
	if !strings.Contains(r.body, "a.deb") || strings.Contains(r.body, ".od-tmp-") {
		t.Error("tmp files must be hidden, real files shown")
	}
	for _, p := range []string{"../", "pool/../..", "%2e%2e", "pool//main", "pool/.od-tmp-123.part"} {
		if r := b.get("/instant/od1/browse?path=" + p); r.code != http.StatusBadRequest {
			t.Errorf("path %q: %d", p, r.code)
		}
	}
	// Through the symlink: os.Root refuses to leave the root.
	if r := b.get("/instant/od1/browse?path=escape/secret.txt"); r.code != http.StatusNotFound {
		t.Errorf("file outside the root through a symlink: %d", r.code)
	}
	r = b.get("/instant/od1/browse?path=big")
	if n := strings.Count(r.body, `<td class="mono" dir="ltr">`); n != browseMaxEntries {
		t.Errorf("listed %d entries, want %d", n, browseMaxEntries)
	}
	if !strings.Contains(r.body, h.srv.i18n["fa"].Tf("instant.truncated", browseMaxEntries)) {
		t.Error("truncation not reported")
	}
	if r := b.get("/instant/od1/browse?path=missing"); r.code != http.StatusNotFound {
		t.Errorf("missing path: %d", r.code)
	}
	// Root not mounted.
	must(t, os.RemoveAll(h.odRoot))
	if r := b.get("/instant/od1/browse"); r.code != http.StatusOK || !strings.Contains(r.body, h.srv.i18n["fa"].T("instant.root_missing")) {
		t.Errorf("missing root: %d", r.code)
	}
}

func TestInstantStats(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("vera", store.RoleViewer)
	r := b.get("/instant")
	// 35 hits, 15 misses in the last 24 h → 70.0%.
	for _, want := range []string{">35<", ">15<", "70.0%", "2.0 KiB"} {
		if !strings.Contains(r.body, want) {
			t.Errorf("instant list lacks %q", want)
		}
	}
	r = b.get("/instant/od1")
	if strings.Count(r.body, `class="bar-hit"`) != 48 || !strings.Contains(r.body, "<svg") {
		t.Errorf("hourly chart: %d bars", strings.Count(r.body, `class="bar-hit"`))
	}
}

func TestNotificationsAndUsers(t *testing.T) {
	h := newHarness(t)
	b, csrf := h.loginAs("ada", store.RoleAdmin)
	ns, _ := h.ro.ListNotifications(context.Background(), store.NotificationFilter{})
	r := b.post("/notifications/read", url.Values{"csrf": {csrf}, "id": {fmt.Sprint(ns[0].ID)}})
	if r.code != http.StatusSeeOther || !h.agent.hasCall(fmt.Sprintf("MarkRead panel:ada all=false ids=[%d]", ns[0].ID)) {
		t.Fatalf("mark read: %d %v", r.code, h.agent.callLog())
	}
	if n, _ := h.ro.CountUnread(context.Background()); n != 0 {
		t.Errorf("unread %d", n)
	}
	if r := b.post("/notifications/read", url.Values{"csrf": {csrf}, "id": {"abc"}}); r.code != http.StatusBadRequest {
		t.Errorf("bad id: %d", r.code)
	}

	h.agent.reset()
	r = b.post("/users", url.Values{"csrf": {csrf}, "name": {"Bad Name"}, "role": {"viewer"}, "password": {"long-enough-pw"}})
	if r.code != http.StatusSeeOther || h.agent.hasCall("CreateUser") {
		t.Errorf("invalid user name reached agent: %v", h.agent.callLog())
	}
	r = b.post("/users", url.Values{"csrf": {csrf}, "name": {"newbie"}, "role": {"operator"}, "password": {"long-enough-pw"}})
	if !h.agent.hasCall("CreateUser panel:ada newbie operator") {
		t.Errorf("create: %v", h.agent.callLog())
	}
	page := b.get("/users")
	if !strings.Contains(page.body, "newbie") || !strings.Contains(page.body, h.srv.i18n["fa"].T("flash.user_created")) {
		t.Error("new user or flash not shown")
	}
	for _, tc := range []struct {
		path string
		form url.Values
		call string
	}{
		{"/users/newbie/role", url.Values{"role": {"admin"}}, "SetRole panel:ada newbie admin"},
		{"/users/newbie/password", url.Values{"password": {"another-password"}}, "SetPassword panel:ada newbie another-password"},
		{"/users/newbie/revoke", url.Values{}, "RevokeSessions panel:ada newbie"},
		{"/users/newbie/totp-reset", url.Values{}, "ResetTOTP panel:ada newbie"},
	} {
		tc.form.Set("csrf", csrf)
		if r := b.post(tc.path, tc.form); r.code != http.StatusSeeOther || !h.agent.hasCall(tc.call) {
			t.Errorf("%s: %d %v", tc.path, r.code, h.agent.callLog())
		}
	}
	if r := b.post("/users/newbie/role", url.Values{"csrf": {csrf}, "role": {"root"}}); r.code != http.StatusBadRequest {
		t.Errorf("bad role: %d", r.code)
	}
}

func TestAgentDownStillRenders(t *testing.T) {
	h := newHarness(t)
	b, _ := h.loginAs("vera", store.RoleViewer)
	h.agent.down = true
	for _, p := range []string{"/", "/queue"} {
		r := b.get(p)
		if r.code != http.StatusOK || !strings.Contains(r.body, h.srv.i18n["fa"].T("agent.down")) {
			t.Errorf("%s with agent down: %d", p, r.code)
		}
	}
}

func TestRequestLimitsAndStatic(t *testing.T) {
	h := newHarness(t)
	b, csrf := h.loginAs("olga", store.RoleOperator)
	big := url.Values{"csrf": {csrf}, "path": {strings.Repeat("a", maxFormBytes)}}
	if r := b.post("/instant/od1/purge", big); r.code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", r.code)
	}
	for _, p := range []string{"/static/app.css", "/static/app.js", "/static/fonts/Vazirmatn-var.woff2"} {
		r := b.get(p)
		if r.code != http.StatusOK || len(r.body) == 0 {
			t.Errorf("%s: %d", p, r.code)
		}
		checkHeaders(t, p, r)
	}
	for _, p := range []string{"/static/", "/static/fonts/", "/static/../embed.go"} {
		if r := b.get(p); r.code == http.StatusOK && bytes.Contains([]byte(r.body), []byte("<a href")) {
			t.Errorf("%s: directory listing", p)
		}
	}
	if r := b.get("/nope"); r.code != http.StatusNotFound {
		t.Errorf("404 page: %d", r.code)
	}
}

func TestConfigPage(t *testing.T) {
	h := newHarness(t)
	b, csrf := h.loginAs("ada", store.RoleAdmin)
	f, err := os.OpenFile(filepath.Join(h.cfgDir, "mirrord.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	fmt.Fprintf(f, "# api_token: hunter2\n")
	f.Close()
	r := b.get("/config")
	if r.code != http.StatusOK || strings.Contains(r.body, "hunter2") || !strings.Contains(r.body, "mirrors.yaml") {
		t.Errorf("config page: %d", r.code)
	}
	r = b.post("/config/reload", url.Values{"csrf": {csrf}})
	if r.code != http.StatusSeeOther || !h.agent.hasCall("Reload panel:ada") {
		t.Fatalf("reload: %d", r.code)
	}
	if page := b.get("/config"); !strings.Contains(page.body, h.srv.i18n["fa"].T("flash.reloaded")) || !strings.Contains(page.body, "w1") {
		t.Error("reload result not shown")
	}
	// An invalid file is reported, and pages keep the last valid config.
	must(t, os.WriteFile(filepath.Join(h.cfgDir, "mirrors.yaml"), []byte("mirrors: [{id: BAD}]\n"), 0o644))
	h.advance(5e9)
	if page := b.get("/config"); !strings.Contains(page.body, h.srv.i18n["fa"].T("config.invalid")) {
		t.Error("validation error not shown")
	}
	if page := b.get("/mirrors"); !strings.Contains(page.body, `href="/mirrors/m1"`) {
		t.Error("last valid config not kept")
	}
}

func TestRedactYAML(t *testing.T) {
	tests := []struct{ in, want string }{
		{"token: abc", "token: «redacted»"},
		{"  password: \"p w\"", "  password: «redacted»"},
		{"  token_file: /etc/mirrord/tg.token", "  token_file: /etc/mirrord/tg.token"},
		{"  password_file: /x", "  password_file: /x"},
		{"- api_key: k", "- api_key: «redacted»"},
		{"# api_token: hunter2", "# api_token: «redacted»"},
		{"origin: https://u:p@host/x", "origin: https://«redacted»@host/x"},
		{"name: secretary", "name: secretary"},
		{"chat_ids: [1]", "chat_ids: [1]"},
	}
	for _, tc := range tests {
		if got := redactYAML(tc.in); got != tc.want {
			t.Errorf("redactYAML(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
