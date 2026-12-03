package fetcher

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// ErrForbiddenAddress is returned when the origin resolves to an address the
// fetcher must not contact.
var ErrForbiddenAddress = errors.New("origin address not allowed")

// ErrRedirectBlocked is returned when a redirect leaves the allowed hosts.
var ErrRedirectBlocked = errors.New("redirect not allowed")

const maxRedirects = 5

// deniedPrefixes are special-purpose ranges not covered by the netip
// predicates used in forbiddenIP.
var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved + broadcast
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("100::/64"),        // discard-only
}

var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// forbiddenIP reports whether ip is private, loopback, link-local, CGNAT,
// multicast, unspecified or otherwise reserved. IPv4-mapped and NAT64
// addresses are judged by their embedded IPv4 address.
func forbiddenIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() {
		return true
	}
	for _, p := range deniedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// controlFunc is the net.Dialer Control hook: it sees the address actually
// being connected to (after DNS), so a rebinding answer cannot slip through.
func controlFunc(allowPrivate bool) func(network, address string, _ syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrForbiddenAddress, address)
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrForbiddenAddress, address)
		}
		if !allowPrivate && forbiddenIP(ip) {
			return fmt.Errorf("%w: %s", ErrForbiddenAddress, ip)
		}
		return nil
	}
}

// LookupFunc resolves a host name; tests replace it to avoid real DNS.
type LookupFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

// dialContext resolves with lookup (when set) and dials each address in turn
// through a dialer whose Control hook enforces the address policy.
func dialContext(allowPrivate bool, lookup LookupFunc) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: controlFunc(allowPrivate)}
	if lookup == nil {
		return d.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return d.DialContext(ctx, network, addr)
		}
		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var firstErr error
		for _, ip := range ips {
			c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return c, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		return nil, firstErr
	}
}

// clientConfig is what an origin HTTP client depends on.
type clientConfig struct {
	allowPrivate bool
	insecureTLS  bool
	allowedHosts map[string]bool // lowercase host names (no port)
	rootCAs      *x509.CertPool
	lookup       LookupFunc
	headerWait   time.Duration
}

// newOriginClient builds the HTTP client for one instant mirror. It never
// uses environment proxies and never asks for compressed bodies (the stored
// bytes must be exactly the origin file).
func newOriginClient(cc clientConfig) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialContext(cc.allowPrivate, cc.lookup),
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cc.rootCAs, InsecureSkipVerify: cc.insecureTLS}, //nolint:gosec // insecure_tls is a test-harness-only config switch
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cc.headerWait,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("%w: more than %d redirects", ErrRedirectBlocked, maxRedirects)
			}
			if req.URL.Scheme != "https" && !(req.URL.Scheme == "http" && cc.insecureTLS) {
				return fmt.Errorf("%w: scheme %q", ErrRedirectBlocked, req.URL.Scheme)
			}
			if h := strings.ToLower(req.URL.Hostname()); !cc.allowedHosts[h] {
				return fmt.Errorf("%w: host %q", ErrRedirectBlocked, h)
			}
			return nil
		},
	}
}
