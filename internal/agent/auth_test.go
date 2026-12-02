package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/hamedm311/Mirror-manager-Go/internal/agentapi"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func TestPasswordHash(t *testing.T) {
	h, err := HashPassword("correct horse battery", DefaultArgon2)
	must(t, err)
	if !strings.HasPrefix(h, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Fatalf("hash format: %s", h)
	}
	h2, _ := HashPassword("correct horse battery", DefaultArgon2)
	if h == h2 {
		t.Error("salt not random")
	}
	tests := []struct {
		name, pw, hash string
		ok             bool
		err            bool
	}{
		{"good", "correct horse battery", h, true, false},
		{"wrong", "correct horse batterx", h, false, false},
		{"empty", "", h, false, false},
		{"not phc", "x", "plain", false, true},
		{"bcrypt", "x", "$2y$10$abcdefghijklmnopqrstuv", false, true},
		{"huge memory", "x", "$argon2id$v=19$m=99999999,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA", false, true},
		{"bad salt", "x", "$argon2id$v=19$m=1024,t=1,p=1$!!$aGFzaGhhc2hoYXNoaGFzaA", false, true},
		{"old version", "x", strings.Replace(h, "v=19", "v=16", 1), false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := VerifyPassword(tc.pw, tc.hash)
			if ok != tc.ok || (err != nil) != tc.err {
				t.Errorf("got %v, %v", ok, err)
			}
		})
	}
}

func TestCheckTOTP(t *testing.T) {
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "mirrord", AccountName: "a"})
	must(t, err)
	now := time.Unix(1_800_000_015, 0)
	for _, tc := range []struct {
		name string
		at   time.Time
		ok   bool
	}{
		{"now", now, true},
		{"previous step", now.Add(-30 * time.Second), true},
		{"next step", now.Add(30 * time.Second), true},
		{"two steps old", now.Add(-60 * time.Second), false},
	} {
		code, err := totp.GenerateCodeCustom(key.Secret(), tc.at, totpOpts)
		must(t, err)
		if _, ok := CheckTOTP(key.Secret(), code, now); ok != tc.ok {
			t.Errorf("%s: ok=%v", tc.name, ok)
		}
	}
	if _, ok := CheckTOTP(key.Secret(), "12345", now); ok {
		t.Error("short code accepted")
	}
}

func TestUsersSessionsLogin(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	b := a.Backend()
	ctx := context.Background()
	c := agentapi.Caller{Actor: "ctl:root"}

	if _, err := b.CreateUser(ctx, c, agentapi.CreateUserRequest{Name: "alice", Role: "admin", Password: "short"}); !errors.Is(err, agentapi.ErrInvalid) {
		t.Fatalf("weak password: %v", err)
	}
	u, err := b.CreateUser(ctx, c, agentapi.CreateUserRequest{Name: "alice", Role: "admin", Password: "a long enough pass"})
	must(t, err)
	if _, err := b.CreateUser(ctx, c, agentapi.CreateUserRequest{Name: "alice", Role: "viewer", Password: "a long enough pass"}); !errors.Is(err, agentapi.ErrConflict) {
		t.Fatalf("duplicate user: %v", err)
	}

	login := func(pw, code, ip string) (agentapi.LoginResponse, error) {
		return b.ValidateLogin(ctx, agentapi.Caller{Actor: "panel"}, agentapi.LoginRequest{Name: "alice", Password: pw, TOTP: code, IP: ip})
	}
	res, err := login("a long enough pass", "", "192.0.2.1")
	must(t, err)
	if res.User.ID != u.ID || !res.TOTPEnrollmentRequired {
		t.Errorf("login: %+v", res)
	}
	if _, err := b.ValidateLogin(ctx, c, agentapi.LoginRequest{Name: "bob", Password: "whatever-pw", IP: "192.0.2.1"}); !errors.Is(err, agentapi.ErrInvalidCredentials) {
		t.Errorf("unknown user: %v", err)
	}

	// Sessions.
	hash := strings.Repeat("ab", 32)
	cs, err := b.CreateSession(ctx, c, agentapi.CreateSessionRequest{TokenHash: hash, UserID: u.ID, CSRF: "csrf-token-0123456789"})
	must(t, err)
	if want := e.now().Add(SessionLifetime).Unix(); cs.ExpiresAt < want-2 || cs.ExpiresAt > want+2 {
		t.Errorf("expires_at %d, want ≈%d", cs.ExpiresAt, want)
	}
	must(t, b.TouchSession(ctx, c, hash))
	pr, err := b.SetPassword(ctx, c, "alice", agentapi.SetPasswordRequest{Password: "another long pass"})
	must(t, err)
	if pr.SessionsRevoked != 1 {
		t.Errorf("sessions revoked: %d", pr.SessionsRevoked)
	}
	if err := b.TouchSession(ctx, c, hash); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("session survived password change: %v", err)
	}
	if _, err := b.SetPassword(ctx, c, "nobody", agentapi.SetPasswordRequest{Password: "another long pass"}); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("unknown user password: %v", err)
	}
	// Idle timeout.
	_, err = b.CreateSession(ctx, c, agentapi.CreateSessionRequest{TokenHash: hash, UserID: u.ID, CSRF: "csrf-token-0123456789"})
	must(t, err)
	e.advance(SessionIdle + time.Second)
	if err := b.TouchSession(ctx, c, hash); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("idle session: %v", err)
	}
	if err := b.DeleteSession(ctx, c, hash); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("expired session not deleted: %v", err)
	}

	// Lockout after LoginMaxFailures wrong passwords (from varying IPs so the
	// per-IP limit does not kick in first).
	for i := range LoginMaxFailures {
		if _, err := login("wrong password!", "", "198.51.100."+string(rune('1'+i))); !errors.Is(err, agentapi.ErrInvalidCredentials) {
			t.Fatalf("failure %d: %v", i, err)
		}
	}
	// A locked account answers like a wrong password (no user enumeration),
	// even with the right password.
	if _, err := login("another long pass", "", "203.0.113.9"); !errors.Is(err, agentapi.ErrInvalidCredentials) {
		t.Fatalf("locked account: %v", err)
	}
	if ents, _, _ := a.store.ListAudit(ctx, store.AuditFilter{Action: "login.locked"}); len(ents) != 1 {
		t.Errorf("locked attempt not audited: %+v", ents)
	}
	e.advance(LoginLockFor + time.Second)
	_, err = login("another long pass", "", "203.0.113.9")
	must(t, err)

	// Per-IP rate limit.
	for range LoginRateMax {
		must(t, b.RecordLoginAttempt(ctx, c, agentapi.LoginAttemptRequest{IP: "203.0.113.50"}))
	}
	if _, err := login("another long pass", "", "203.0.113.50"); !errors.Is(err, agentapi.ErrRateLimited) {
		t.Errorf("rate limit: %v", err)
	}

	// TOTP: required once enrolled, replay rejected.
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "mirrord", AccountName: "alice"})
	must(t, err)
	must(t, a.store.SetTOTPSecret(ctx, u.ID, key.Secret()))
	if _, err := login("another long pass", "", "203.0.113.10"); !errors.Is(err, agentapi.ErrTOTPRequired) {
		t.Fatalf("totp required: %v", err)
	}
	code, _ := totp.GenerateCodeCustom(key.Secret(), e.now(), totpOpts)
	res, err = login("another long pass", code, "203.0.113.10")
	must(t, err)
	if res.TOTPEnrollmentRequired {
		t.Error("enrolled admin asked to enrol")
	}
	if _, err := login("another long pass", code, "203.0.113.10"); !errors.Is(err, agentapi.ErrInvalidCredentials) {
		t.Errorf("replayed totp: %v", err)
	}

	// Panel-originated audit entries keep actor and IP.
	must(t, b.Audit(ctx, agentapi.Caller{Actor: "panel:alice", IP: "192.0.2.7"}, agentapi.AuditRequest{Action: "logout"}))
	entries, _, err := a.store.ListAudit(ctx, store.AuditFilter{Action: "logout"})
	must(t, err)
	if len(entries) != 1 || entries[0].IP != "192.0.2.7" || entries[0].Actor != "panel:alice" {
		t.Errorf("audit: %+v", entries)
	}
	if ents, _, _ := a.store.ListAudit(ctx, store.AuditFilter{Action: "login.failed"}); len(ents) < LoginMaxFailures {
		t.Errorf("failed logins not audited: %d", len(ents))
	}
}

func TestPauseResume(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	b := a.Backend()
	ctx := context.Background()
	p, err := b.Pause(ctx, ctl, "m1")
	must(t, err)
	if !p.Paused {
		t.Fatal(p)
	}
	st, _ := a.store.GetMirrorState(ctx, "m1")
	if !st.Paused {
		t.Fatal("not paused in db")
	}
	p, err = b.Resume(ctx, ctl, "m1")
	must(t, err)
	if p.Paused {
		t.Fatal(p)
	}
	if _, err := b.Pause(ctx, ctl, "zzz"); !errors.Is(err, agentapi.ErrNotFound) {
		t.Errorf("unknown mirror: %v", err)
	}
}
