package config

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// UnixAddrPrefix marks a unix-socket address ("unix:/run/x/y.sock") in
// nginx.fetcher_addr and the fetcher's admin address.
const UnixAddrPrefix = "unix:"

// socketPathRe is the charset of a socket path that may be written into an
// nginx config (proxy_pass http://unix:<path>:).
var socketPathRe = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// maxSocketPath is sizeof(sockaddr_un.sun_path) - 1 on Linux.
const maxSocketPath = 107

// SplitAddr parses a listen/dial address: "unix:<absolute path>" (network
// "unix") or a literal "ip:port" (network "tcp", the address normalised).
func SplitAddr(addr string) (network, address string, err error) {
	if p, ok := strings.CutPrefix(addr, UnixAddrPrefix); ok {
		if err := checkAbsClean(p); err != nil {
			return "", "", fmt.Errorf("unix socket %w", err)
		}
		if !socketPathRe.MatchString(p) || len(p) > maxSocketPath {
			return "", "", fmt.Errorf("unix socket path %q: want [A-Za-z0-9._/-], at most %d bytes", p, maxSocketPath)
		}
		return "unix", p, nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", fmt.Errorf("%q must be unix:/path or ip:port", addr)
	}
	ip := net.ParseIP(host)
	n, perr := strconv.Atoi(port)
	if ip == nil || perr != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("%q must be unix:/path or ip:port", addr)
	}
	return "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(n)), nil
}
