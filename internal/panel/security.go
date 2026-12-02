package panel

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/sys/unix"
)

// csp allows only same-origin resources: no inline script or style, no
// framing, forms only to the panel itself.
const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; " +
	"connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// securityHeaders sets the headers every response carries.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

// limitBody bounds request bodies and refuses cross-site unsafe requests.
func (s *Server) limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.ContentLength > maxFormBytes {
				s.renderError(w, r, http.StatusRequestEntityTooLarge, "err.too_large")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
			// Browsers send Sec-Fetch-Site; a cross-site form post is never
			// legitimate (the cookies are SameSite=Strict anyway).
			if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
				s.renderError(w, r, http.StatusForbidden, "err.csrf")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// recoverer turns a panic into a 500 page and a log entry.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.Error("panel: panic", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// safeNext returns p if it is a same-origin path ("/x", not "//x" or "/\x",
// no scheme or host, no control characters), else "/".
func safeNext(p string) string {
	if p == "" || len(p) > 1024 || p[0] != '/' {
		return "/"
	}
	if len(p) > 1 && (p[1] == '/' || p[1] == '\\') {
		return "/"
	}
	if strings.ContainsRune(p, '\\') || strings.ContainsFunc(p, unicode.IsControl) {
		return "/"
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") ||
		strings.HasPrefix(u.Path, "//") {
		return "/"
	}
	// Never bounce back into the login flow.
	if u.Path == "/login" || strings.HasPrefix(u.Path, "/login/") || u.Path == "/logout" {
		return "/"
	}
	return p
}

// peerKey carries the unix-socket peer credentials of a connection.
type peerKey struct{}

type unixPeer struct {
	uid int
	ok  bool // SO_PEERCRED could be read
}

// ConnContext is the http.Server ConnContext of the panel: it records the
// SO_PEERCRED uid of a unix-socket connection, which clientIP uses to decide
// whether the peer is the trusted reverse proxy.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	p := unixPeer{uid: -1}
	if raw, err := uc.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) {
			if cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); err == nil {
				p.uid, p.ok = int(cred.Uid), true
			}
		})
	}
	return context.WithValue(ctx, peerKey{}, p)
}

// clientIP is the end-user address. The trusted proxy header counts only
// when the peer is the trusted proxy: a unix-socket peer whose uid is in
// ProxyUIDs, or a TCP peer in TrustedProxies. Otherwise it is the TCP peer
// address, or 127.0.0.1 for any other unix-socket client (all of them share
// one login rate-limit bucket).
func (s *Server) clientIP(r *http.Request) string {
	var (
		remote  netip.Addr
		trusted bool
	)
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		remote = ap.Addr().Unmap()
	}
	if p, ok := r.Context().Value(peerKey{}).(unixPeer); ok {
		trusted = p.ok && slices.Contains(s.opts.ProxyUIDs, p.uid)
		remote = netip.Addr{}
	} else if remote.IsValid() {
		trusted = slices.Contains(s.opts.TrustedProxies, remote)
	}
	if trusted {
		if v := strings.TrimSpace(r.Header.Get(s.opts.TrustedIPHeader)); v != "" {
			if a, err := netip.ParseAddr(v); err == nil {
				return a.Unmap().String()
			}
		}
	}
	if remote.IsValid() {
		return remote.String()
	}
	return "127.0.0.1"
}
