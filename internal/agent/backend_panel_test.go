package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pquerna/otp/totp"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func TestPanelUserManagement(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	b := a.Backend()
	ctx := context.Background()
	c := agentapi.Caller{Actor: "panel:root"}

	admin, err := b.CreateUser(ctx, c, agentapi.CreateUserRequest{Name: "alice", Role: "admin", Password: "a long enough pass"})
	must(t, err)
	bob, err := b.CreateUser(ctx, c, agentapi.CreateUserRequest{Name: "bob", Role: "viewer", Password: "a long enough pass"})
	must(t, err)
	newSession := func(uid int64, hash string) {
		t.Helper()
		_, err := b.CreateSession(ctx, c, agentapi.CreateSessionRequest{TokenHash: hash, UserID: uid, CSRF: "csrf-token-0123456789"})
		must(t, err)
	}
	h1, h2 := strings.Repeat("a1", 32), strings.Repeat("b2", 32)

	// Last admin cannot be demoted.
	if _, err := b.SetRole(ctx, c, "alice", agentapi.SetRoleRequest{Role: "viewer"}); !errors.Is(err, agentapi.ErrConflict) {
		t.Fatalf("demote last admin: %v", err)
	}
	if _, err := b.SetRole(ctx, c, "nobody", agentapi.SetRoleRequest{Role: "viewer"}); !errors.Is(err, agentapi.ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	// Role change revokes sessions.
	newSession(bob.ID, h1)
	res, err := b.SetRole(ctx, c, "bob", agentapi.SetRoleRequest{Role: "admin"})
	must(t, err)
	if res.SessionsRevoked != 1 {
		t.Errorf("revoked %d", res.SessionsRevoked)
	}
	u, _ := a.store.GetUserByName(ctx, "bob")
	if u.Role != "admin" {
		t.Errorf("role %q", u.Role)
	}
	// Two admins now: alice can be demoted.
	_, err = b.SetRole(ctx, c, "alice", agentapi.SetRoleRequest{Role: "operator"})
	must(t, err)

	// Revoke sessions.
	newSession(admin.ID, h1)
	newSession(admin.ID, h2)
	rs, err := b.RevokeSessions(ctx, c, "alice")
	must(t, err)
	if rs.SessionsRevoked != 2 {
		t.Errorf("revoked %d", rs.SessionsRevoked)
	}

	// TOTP enrolment: wrong code refused, right code stores the secret and
	// cannot be replayed for a login.
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "mirrord", AccountName: "bob"})
	must(t, err)
	enrollLogin := func() string {
		t.Helper()
		res, err := b.ValidateLogin(ctx, c, agentapi.LoginRequest{Name: "bob", Password: "a long enough pass", IP: "192.0.2.9"})
		must(t, err)
		if !res.TOTPEnrollmentRequired || res.EnrollmentNonce == "" {
			t.Fatalf("login of an admin without totp: %+v", res)
		}
		return res.EnrollmentNonce
	}
	// A ticket is refused without its nonce, and after a password reset or
	// a session revocation that happened while it was pending.
	code0, _ := totp.GenerateCodeCustom(key.Secret(), e.now(), totpOpts)
	if err := b.EnrollTOTP(ctx, c, "bob", agentapi.EnrollTOTPRequest{Secret: key.Secret(), Code: code0}); !errors.Is(err, agentapi.ErrConflict) {
		t.Fatalf("enrol without ticket: %v", err)
	}
	for name, revoke := range map[string]func(){
		"password reset": func() {
			_, err := b.SetPassword(ctx, c, "bob", agentapi.SetPasswordRequest{Password: "a long enough pass"})
			must(t, err)
		},
		"sessions revoked": func() { _, err := b.RevokeSessions(ctx, c, "bob"); must(t, err) },
		"totp reset":       func() { must(t, b.ResetTOTP(ctx, c, "bob")) },
	} {
		nonce := enrollLogin()
		revoke()
		if err := b.EnrollTOTP(ctx, c, "bob", agentapi.EnrollTOTPRequest{Secret: key.Secret(), Code: code0, Nonce: nonce}); !errors.Is(err, agentapi.ErrConflict) {
			t.Fatalf("enrol after %s: %v", name, err)
		}
	}
	if u, _ := a.store.GetUserByName(ctx, "bob"); u.TOTPSecret != "" {
		t.Fatal("secret stored through a revoked ticket")
	}
	nonce := enrollLogin()
	if err := b.EnrollTOTP(ctx, c, "bob", agentapi.EnrollTOTPRequest{Secret: key.Secret(), Code: "000000", Nonce: nonce}); !errors.Is(err, agentapi.ErrInvalidCredentials) {
		// 000000 could be the real code once in a million runs.
		if err != nil {
			t.Fatalf("bad code: %v", err)
		}
	}
	code, _ := totp.GenerateCodeCustom(key.Secret(), e.now(), totpOpts)
	if u, _ := a.store.GetUserByName(ctx, "bob"); u.TOTPSecret == "" {
		must(t, b.EnrollTOTP(ctx, c, "bob", agentapi.EnrollTOTPRequest{Secret: key.Secret(), Code: code, Nonce: nonce}))
	}
	u, _ = a.store.GetUserByName(ctx, "bob")
	if u.TOTPSecret != key.Secret() {
		t.Fatal("secret not stored")
	}
	if err := b.EnrollTOTP(ctx, c, "bob", agentapi.EnrollTOTPRequest{Secret: key.Secret(), Code: code, Nonce: nonce}); !errors.Is(err, agentapi.ErrConflict) {
		t.Errorf("re-enrol: %v", err)
	}
	if _, err := b.ValidateLogin(ctx, c, agentapi.LoginRequest{Name: "bob", Password: "a long enough pass", TOTP: code, IP: "192.0.2.1"}); !errors.Is(err, agentapi.ErrInvalidCredentials) {
		t.Errorf("enrolment code replayed for login: %v", err)
	}
	// Reset clears the secret and sessions.
	newSession(bob.ID, h1)
	must(t, b.ResetTOTP(ctx, c, "bob"))
	u, _ = a.store.GetUserByName(ctx, "bob")
	if u.TOTPSecret != "" {
		t.Error("secret not cleared")
	}
	if ss, _ := a.store.ListUserSessions(ctx, bob.ID); len(ss) != 0 {
		t.Errorf("sessions after reset: %d", len(ss))
	}
	for _, action := range []string{"user.role", "user.sessions_revoke", "user.totp_enroll", "user.totp_reset"} {
		if ents, _, _ := a.store.ListAudit(ctx, store.AuditFilter{Action: action}); len(ents) == 0 {
			t.Errorf("%s not audited", action)
		}
	}
}

func TestMarkNotificationsRead(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	b := a.Backend()
	ctx := context.Background()
	c := agentapi.Caller{Actor: "panel:alice"}
	var ids []int64
	for i := range 3 {
		id, err := a.store.InsertNotification(ctx, store.Notification{TS: int64(100 + i), Event: "run_failed", Subject: "m1",
			Severity: "warn", Message: "x", DedupKey: "k"})
		must(t, err)
		ids = append(ids, id)
	}
	r, err := b.MarkNotificationsRead(ctx, c, agentapi.MarkReadRequest{IDs: ids[:1]})
	must(t, err)
	if r.Marked != 1 {
		t.Errorf("marked %d", r.Marked)
	}
	r, err = b.MarkNotificationsRead(ctx, c, agentapi.MarkReadRequest{All: true})
	must(t, err)
	if r.Marked != 2 {
		t.Errorf("marked all %d", r.Marked)
	}
	if n, _ := a.store.CountUnread(ctx); n != 0 {
		t.Errorf("unread %d", n)
	}
}
