package agentapi

import (
	"strings"
	"testing"
)

func TestValidPurgePath(t *testing.T) {
	tests := []struct {
		p    string
		want bool
	}{
		{"", true},
		{"file.deb", true},
		{"pool/main/a/apt/apt_2.0_amd64.deb", true},
		{"dir with space/ünïcode.txt", true},
		{"/abs", false},
		{"/", false},
		{"a//b", false},
		{"a/", false},
		{"./a", false},
		{"a/./b", false},
		{"a/../b", false},
		{"..", false},
		{"a/.od-tmp-xyz", false},
		{".od-tmp-1", false},
		{"a/.od-tmpfine", true},
		{" a", false},
		{"a ", false},
		{"a\x00b", false},
		{"a\nb", false},
		{"a\x7fb", false},
		{"\xff\xfe", false},
		{strings.Repeat("a", 255), true},
		{strings.Repeat("a", 256), false},
		{strings.Repeat("a/", 512) + "b", false}, // > 1024 bytes
	}
	for _, tt := range tests {
		if got := ValidPurgePath(tt.p); got != tt.want {
			t.Errorf("ValidPurgePath(%q) = %v, want %v", tt.p, got, tt.want)
		}
	}
}

func TestValidActor(t *testing.T) {
	tests := []struct {
		s    string
		want bool
	}{
		{"panel:alice", true},
		{"ctl:root", true},
		{"agent", true},
		{"user@example.com", true},
		{"a+b.c-d_e", true},
		{"", false},
		{":x", false},
		{"a b", false},
		{"a\nb", false},
		{"a/b", false},
		{strings.Repeat("a", 64), true},
		{strings.Repeat("a", 65), false},
	}
	for _, tt := range tests {
		if got := ValidActor(tt.s); got != tt.want {
			t.Errorf("ValidActor(%q) = %v, want %v", tt.s, got, tt.want)
		}
	}
}

func TestValidIDsAndNames(t *testing.T) {
	ids := map[string]bool{"ubuntu": true, "debian-cd": true, "0ad": true, "-x": false, "A": false, "a.b": false, "": false, strings.Repeat("a", 63): true, strings.Repeat("a", 64): false}
	for s, want := range ids {
		if got := ValidID(s); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", s, got, want)
		}
	}
	names := map[string]bool{"alice": true, "a.b-c_d": true, "1a": false, "Alice": false, "": false, "a b": false, strings.Repeat("a", 32): true, strings.Repeat("a", 33): false}
	for s, want := range names {
		if got := ValidUserName(s); got != want {
			t.Errorf("ValidUserName(%q) = %v, want %v", s, got, want)
		}
	}
	hashes := map[string]bool{hash64: true, strings.ToUpper(hash64): false, hash64[:63]: false, hash64 + "0": false, strings.Repeat("g", 64): false}
	for s, want := range hashes {
		if got := ValidTokenHash(s); got != want {
			t.Errorf("ValidTokenHash(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestRequestValidate(t *testing.T) {
	okSess := CreateSessionRequest{TokenHash: hash64, UserID: 1, CSRF: strings.Repeat("A", 32), IP: "10.0.0.1", UserAgent: "curl/8"}
	tests := []struct {
		name string
		v    interface{ validate() error }
		ok   bool
	}{
		{"user ok", CreateUserRequest{Name: "bob", Role: RoleViewer, Password: "pw"}, true},
		{"user long password", CreateUserRequest{Name: "bob", Role: RoleViewer, Password: strings.Repeat("x", maxPassword+1)}, false},
		{"user invalid utf8 password", CreateUserRequest{Name: "bob", Role: RoleViewer, Password: "\xff"}, false},
		{"session ok", okSess, true},
		{"session v6 ip", func() CreateSessionRequest { s := okSess; s.IP = "2001:db8::1"; return s }(), true},
		{"session long UA", func() CreateSessionRequest { s := okSess; s.UserAgent = strings.Repeat("a", maxUserAgent+1); return s }(), false},
		{"session bad csrf char", func() CreateSessionRequest { s := okSess; s.CSRF = strings.Repeat("a", 20) + "="; return s }(), false},
		{"login ok no totp", LoginRequest{Name: "a", Password: "p", IP: "1.2.3.4"}, true},
		{"login totp 8", LoginRequest{Name: "a", Password: "p", TOTP: "12345678", IP: "1.2.3.4"}, true},
		{"login totp 5", LoginRequest{Name: "a", Password: "p", TOTP: "12345", IP: "1.2.3.4"}, false},
		{"audit ok", AuditRequest{Action: "auth.logout", Target: "alice", Detail: "a\tb\nc"}, true},
		{"audit target newline", AuditRequest{Action: "x", Target: "a\nb"}, false},
		{"audit long detail", AuditRequest{Action: "x", Detail: strings.Repeat("d", maxDetail+1)}, false},
		{"purge ok", PurgeRequest{Path: "a/b"}, true},
		{"attempt v6", LoginAttemptRequest{IP: "::1"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.v.validate()
			if (err == nil) != tt.ok {
				t.Errorf("validate() = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestCodeHTTPStatus(t *testing.T) {
	seen := map[int]bool{}
	for _, c := range []Code{CodeBadRequest, CodeForbidden, CodeNotFound, CodeMethodNotAllowed, CodeConflict,
		CodeInvalid, CodeInvalidCredentials, CodeLocked, CodeRateLimited, CodeTooLarge, CodeUnsupportedMedia,
		CodeUnavailable, CodeInternal} {
		st := c.HTTPStatus()
		if st < 400 || st > 599 {
			t.Errorf("%s -> %d", c, st)
		}
		seen[st] = true
	}
	if Code("whatever").HTTPStatus() != 500 {
		t.Error("unknown code should map to 500")
	}
	if len(seen) != 13 {
		t.Errorf("expected distinct statuses per listed code, got %d", len(seen))
	}
}
