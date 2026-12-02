package ondemand

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
)

// nginx file names and markers.
const (
	// LogFormatName is the http-level log_format every instant-mirror vhost
	// logs with; $upstream_addr empty = HIT (served from disk by nginx),
	// set = MISS (the fetcher was asked).
	LogFormatName = "od_hitmiss"
	// LogFormatFile holds the log_format; it sorts before the vhosts so
	// nginx knows the format when it reads their access_log lines.
	LogFormatFile = "00-od-logformat.conf"
	// ConfPrefix + <id> + ConfSuffix is the vhost file of one instant mirror.
	ConfPrefix = "ondemand-"
	ConfSuffix = ".conf"
	// ManagedMarker starts every generated file; files without it are never
	// touched (rewritten or removed).
	ManagedMarker = "# managed by mirrord"
	// StaticPrefix is the internal location the fetcher redirects to.
	StaticPrefix = fetcher.StaticPrefix
	// DefaultAcmeRoot is the HTTP-01 webroot (acme.sh --webroot).
	DefaultAcmeRoot = "/var/www/mirrord-acme"
)

// LogFormat is the od_hitmiss format of the old system (config_gen.py),
// kept byte for byte so the stats parser reads old and new logs alike.
const LogFormat = `'$remote_addr - $remote_user [$time_local] "$request" ` +
	`$status $body_bytes_sent "$http_referer" "$http_user_agent" ` +
	`ua="$upstream_addr" rt=$request_time urt="$upstream_response_time"'`

// ConfOptions are the global inputs of the vhost generator.
type ConfOptions struct {
	FetcherAddr      string        // unix:/path or ip:port of the fetcher
	LogDir           string        // access logs: <LogDir>/<id>.log
	ProxyReadTimeout time.Duration // fetcher read timeout (long first downloads)
	AcmeRoot         string        // HTTP-01 webroot, default DefaultAcmeRoot
	ListenHTTP       string        // default "80"
	ListenHTTPS      string        // default "443"
	// CertExists decides whether an acme certificate is already issued
	// (only then is 443 configured); default: the file exists.
	CertExists func(path string) bool
}

// OptionsFrom fills ConfOptions from mirrord.yaml.
func OptionsFrom(g config.Global) ConfOptions {
	return ConfOptions{FetcherAddr: g.Nginx.FetcherAddr, LogDir: g.Nginx.LogDir, ProxyReadTimeout: g.Nginx.ProxyReadTimeout.Duration}
}

func (o *ConfOptions) defaults() {
	if o.AcmeRoot == "" {
		o.AcmeRoot = DefaultAcmeRoot
	}
	if o.ListenHTTP == "" {
		o.ListenHTTP = "80"
	}
	if o.ListenHTTPS == "" {
		o.ListenHTTPS = "443"
	}
	if o.ProxyReadTimeout <= 0 {
		o.ProxyReadTimeout = config.DefaultProxyReadTimeout
	}
	if o.CertExists == nil {
		o.CertExists = func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular()
		}
	}
}

var (
	odIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	odHostRe   = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	safePathRe = regexp.MustCompile(`^/[A-Za-z0-9._+/-]*$`)
	listenRe   = regexp.MustCompile(`^(([0-9]{1,3}\.){3}[0-9]{1,3}:|\[[0-9a-fA-F:.]+\]:)?[0-9]{1,5}$`)
)

// checkPath accepts clean absolute paths made of a conservative charset
// (nginx values are unquoted here: no spaces, quotes, ';', '{', '$' or '#').
func checkPath(what, p string) error {
	if !safePathRe.MatchString(p) || p == "/" || strings.Contains(p, "//") || strings.HasSuffix(p, "/") ||
		strings.Contains(p+"/", "/../") || strings.Contains(p+"/", "/./") {
		return fmt.Errorf("%s %q is not a clean absolute path of [A-Za-z0-9._+/-]", what, p)
	}
	return nil
}

func checkFetcher(addr string) (string, error) {
	network, a, err := config.SplitAddr(addr)
	if err != nil {
		return "", fmt.Errorf("fetcher address: %w", err)
	}
	if network == "unix" {
		// nginx: http://unix:<path>:<uri>; the empty uri keeps the request URI.
		return "unix:" + a + ":", nil
	}
	return a, nil
}

// tlsFiles returns the certificate pair to listen on 443 with ("" = no TLS).
func tlsFiles(o config.OnDemand, opt ConfOptions) (cert, key string) {
	switch o.TLS.Mode {
	case "manual":
		return o.TLS.Cert, o.TLS.Key
	case "acme", "":
		cert, key = o.TLS.Cert, o.TLS.Key
		if cert == "" {
			// acme.sh layout used by the old system (ssl_mode=auto).
			cert = "/etc/nginx/ssl/" + o.Domain + "_EC256/fullchain.cer"
			key = "/etc/nginx/ssl/" + o.Domain + "_EC256/private.key"
		}
		if opt.CertExists(cert) && opt.CertExists(key) {
			return cert, key
		}
	}
	return "", ""
}

// RenderVhost generates the nginx server block of one instant mirror with
// the semantics of the old ondemand/config_gen.py:
//
//   - ttl 0 (classic): location / { try_files $uri @miss; } — a cached file
//     is served by nginx alone; a miss goes to the internal @miss location,
//     which proxies to the fetcher with X-OD-Mirror: <id>;
//   - ttl > 0: every request of location / goes to the fetcher (freshness
//     decision); bytes are still served by nginx through X-Accel-Redirect;
//   - enabled: false: cached files are still served by nginx, a miss
//     answers 404 without reaching the fetcher (the old "disable blocks only
//     misses" behaviour); only deleting the mirror removes its vhost;
//   - /__od-static/<id>/ is internal and aliases the storage root;
//   - anything matching \.od-tmp- answers 404 (partial downloads);
//   - the ACME HTTP-01 challenge is served before any of that;
//   - listen 80, and 443 ssl when a certificate is configured (manual) or
//     already issued (acme);
//   - access_log <log_dir>/<id>.log od_hitmiss; proxy_read_timeout from
//     mirrord.yaml (default 3600 s, so long first downloads do not 504).
//
// Every value is validated against a strict pattern before it is written.
func RenderVhost(o config.OnDemand, opt ConfOptions) ([]byte, error) {
	opt.defaults()
	var errs []error
	if !odIDRe.MatchString(o.ID) {
		errs = append(errs, fmt.Errorf("id %q", o.ID))
	}
	names := []string{o.Domain}
	for _, a := range o.Aliases {
		if a != o.Domain {
			names = append(names, a)
		}
	}
	for _, n := range names {
		if len(n) > 253 || !odHostRe.MatchString(n) {
			errs = append(errs, fmt.Errorf("server name %q", n))
		}
	}
	for _, p := range []struct{ what, v string }{{"root", o.Root}, {"log_dir", opt.LogDir}, {"acme root", opt.AcmeRoot}} {
		if err := checkPath(p.what, p.v); err != nil {
			errs = append(errs, err)
		}
	}
	upstream, err := checkFetcher(opt.FetcherAddr)
	if err != nil {
		errs = append(errs, err)
	}
	for _, l := range []string{opt.ListenHTTP, opt.ListenHTTPS} {
		if !listenRe.MatchString(l) {
			errs = append(errs, fmt.Errorf("listen %q", l))
		}
	}
	cert, key := tlsFiles(o, opt)
	if cert != "" {
		if err := checkPath("tls.cert", cert); err != nil {
			errs = append(errs, err)
		}
		if err := checkPath("tls.key", key); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("nginx conf for instant mirror %q: %w", o.ID, errors.Join(errs...))
	}
	timeout := int64((opt.ProxyReadTimeout + time.Second - 1) / time.Second)

	var b bytes.Buffer
	fmt.Fprintf(&b, "%s — instant mirror %s (generated from ondemand.yaml; do not edit)\n", ManagedMarker, o.ID)
	b.WriteString("server {\n")
	fmt.Fprintf(&b, "    listen %s;\n", opt.ListenHTTP)
	if cert != "" {
		fmt.Fprintf(&b, "    listen %s ssl;\n    ssl_certificate %s;\n    ssl_certificate_key %s;\n", opt.ListenHTTPS, cert, key)
	}
	fmt.Fprintf(&b, "    server_name %s;\n", strings.Join(names, " "))
	fmt.Fprintf(&b, "    root %s;\n", o.Root)
	b.WriteString("    autoindex off;\n")
	fmt.Fprintf(&b, "    access_log %s/%s.log %s;\n\n", opt.LogDir, o.ID, LogFormatName)
	b.WriteString("    # ACME HTTP-01 challenge, before anything reaches the fetcher\n")
	fmt.Fprintf(&b, "    location /.well-known/acme-challenge/ { alias %s/.well-known/acme-challenge/; }\n\n", opt.AcmeRoot)
	b.WriteString("    # a partial download is never served, even if left on disk\n")
	b.WriteString("    location ~ \\.od-tmp- { return 404; }\n\n")
	b.WriteString("    # internal delivery after the fetcher stored the file (X-Accel-Redirect)\n")
	fmt.Fprintf(&b, "    location %s%s/ {\n        internal;\n        alias %s/;\n    }\n\n", StaticPrefix, o.ID, o.Root)
	proxy := fmt.Sprintf("        proxy_pass http://%s;\n        proxy_set_header %s %s;\n"+
		"        proxy_http_version 1.1;\n        proxy_connect_timeout 10s;\n        proxy_read_timeout %ds;\n"+
		"        proxy_buffering off;\n", upstream, fetcher.MirrorHeader, o.ID, timeout)
	switch {
	case !o.Enabled:
		// Old behaviour (ON_DEMAND_MIRROR_SECURITY): disable blocks only the
		// misses; files already on disk keep being served.
		b.WriteString("    # disabled: cached files are still served; a miss is refused (no origin traffic)\n")
		b.WriteString("    location / {\n        try_files $uri @miss;\n    }\n\n")
		b.WriteString("    location @miss {\n        internal;\n        return 404;\n    }\n")
	case o.TTL.Duration > 0:
		b.WriteString("    # ttl > 0: the fetcher decides freshness; bytes are still served by nginx (accel)\n")
		b.WriteString("    location / {\n" + proxy + "    }\n")
	default:
		b.WriteString("    # ttl 0: a cached file is served by nginx alone; a miss goes to the fetcher\n")
		b.WriteString("    location / {\n        try_files $uri @miss;\n    }\n\n")
		b.WriteString("    location @miss {\n        internal;\n" + proxy + "    }\n")
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// RenderLogFormat is the http-level snippet defining od_hitmiss.
func RenderLogFormat() []byte {
	return []byte(ManagedMarker + " — log format of the instant-mirror vhosts (hit = empty ua)\n" +
		"log_format " + LogFormatName + " " + LogFormat + ";\n")
}

// ConfName is the vhost file name of an instant mirror.
func ConfName(id string) string { return ConfPrefix + id + ConfSuffix }

// DesiredFiles returns the managed files conf_dir should contain: one vhost
// per configured instant mirror (a disabled one keeps serving its cache, see
// RenderVhost) plus the log format (only when there is at least one vhost).
func DesiredFiles(cfg *config.Config, opt ConfOptions) (map[string][]byte, error) {
	out := map[string][]byte{}
	var errs []error
	for _, o := range cfg.OnDemand {
		b, err := RenderVhost(o, opt)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out[ConfName(o.ID)] = b
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if len(out) > 0 {
		out[LogFormatFile] = RenderLogFormat()
	}
	return out, nil
}
