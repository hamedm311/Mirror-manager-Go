package panel

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestClientIPTrustsOnlyTheProxy: X-Real-IP is the client address only when
// the peer is the trusted proxy; a direct local client cannot choose it (the
// login rate limit and the audit log are keyed by it).
func TestClientIPTrustsOnlyTheProxy(t *testing.T) {
	s := &Server{opts: Options{TrustedIPHeader: "X-Real-IP",
		TrustedProxies: []netip.Addr{netip.MustParseAddr("127.0.0.1")}, ProxyUIDs: []int{4242}}}
	req := func(remote, hdr string, ctx context.Context) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		r.RemoteAddr = remote
		if hdr != "" {
			r.Header.Set("X-Real-IP", hdr)
		}
		return r
	}
	bg := context.Background()
	unixAs := func(uid int) context.Context { return context.WithValue(bg, peerKey{}, unixPeer{uid: uid, ok: true}) }
	for _, tt := range []struct {
		name, remote, hdr string
		ctx               context.Context
		want              string
	}{
		{"tcp trusted proxy", "127.0.0.1:5555", "203.0.113.9", bg, "203.0.113.9"},
		{"tcp trusted proxy, no header", "127.0.0.1:5555", "", bg, "127.0.0.1"},
		{"tcp other peer forges header", "192.0.2.50:5555", "203.0.113.9", bg, "192.0.2.50"},
		{"unix proxy uid", "@", "203.0.113.9", unixAs(4242), "203.0.113.9"},
		{"unix other uid forges header", "@", "203.0.113.9", unixAs(1001), "127.0.0.1"},
		{"unix cred unknown", "@", "203.0.113.9", context.WithValue(bg, peerKey{}, unixPeer{uid: -1}), "127.0.0.1"},
		{"trusted proxy, garbage header", "127.0.0.1:5555", "x", bg, "127.0.0.1"},
	} {
		if got := s.clientIP(req(tt.remote, tt.hdr, tt.ctx)); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestConnContextPeerCred: a real unix-socket connection gets the peer's uid.
func TestConnContextPeerCred(t *testing.T) {
	dir, err := os.MkdirTemp("", "pcc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := net.Dial("unix", filepath.Join(dir, "s.sock"))
		if err == nil {
			time.Sleep(200 * time.Millisecond)
			c.Close()
		}
	}()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	p, ok := ConnContext(context.Background(), c).Value(peerKey{}).(unixPeer)
	if !ok || !p.ok || p.uid != os.Getuid() {
		t.Fatalf("peer = %+v %v, want uid %d", p, ok, os.Getuid())
	}
}
