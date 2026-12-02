package legacy

import (
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

var odCols = []string{"name", "domain", "filename", "origin_base", "origin_host", "storage_root",
	"enabled", "max_concurrent", "max_file_mb", "allow_insecure_origin", "ttl_sec", "stale_grace_sec",
	"max_cache_mb", "aliases_json", "ssl_mode", "ssl_cert_path", "ssl_key_path", "redirect_hosts",
	"fetch_connections", "parallel_min_mb"}

var listSep = regexp.MustCompile(`[\s,،;]+`)

// splitHosts mirrors the old _parse_redirect_hosts: split, lowercase, trim dots, dedupe.
func splitHosts(raw string) []string {
	var out []string
	for _, p := range listSep.Split(strings.ToLower(strings.TrimSpace(raw)), -1) {
		p = strings.Trim(strings.TrimSpace(p), ".")
		if p != "" && !contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

var sslModes = map[string]string{"off": "none", "auto": "acme", "manual": "manual"}

func (im *importer) ondemand() error {
	rows, ok, err := im.selectRows("ondemand_mirrors", odCols, "id")
	if err != nil {
		return err
	}
	if !ok {
		return nil // instant mirrors were added in a later old release
	}
	used := map[string]bool{}
	for _, r := range rows {
		name := r.str("name")
		id := sanitizeID(name)
		for b, n := id, 2; used[id]; n++ {
			id = b + "-" + strconv.Itoa(n)
		}
		used[id] = true
		w := func(format string, a ...any) { im.res.warn("instant mirror %s: "+format, append([]any{id}, a...)...) }
		if id != name {
			w("old name %q becomes id %q (the X-OD-Mirror value; the agent regenerates the nginx vhost)", name, id)
		}
		o := config.OnDemand{
			ID:               id,
			Domain:           strings.ToLower(r.str("domain")),
			Enabled:          r.isNull("enabled") || r.i64("enabled") == 1,
			Origin:           strings.TrimRight(r.str("origin_base"), "/"),
			Root:             path.Clean(r.str("storage_root")),
			TTL:              config.Duration{Duration: time.Duration(r.i64("ttl_sec")) * time.Second},
			MaxConcurrent:    int(r.i64("max_concurrent")),
			MaxFileMB:        int(r.i64("max_file_mb")),
			MaxCacheMB:       int(r.i64("max_cache_mb")),
			FetchConnections: int(r.i64("fetch_connections")),
			ParallelMinMB:    int(r.i64("parallel_min_mb")),
			RedirectHosts:    splitHosts(r.str("redirect_hosts")),
		}
		if r.isNull("stale_grace_sec") {
			o.StaleGrace.Duration = config.DefaultODStaleGrace
		} else {
			o.StaleGrace.Duration = time.Duration(r.i64("stale_grace_sec")) * time.Second
		}
		if r.isNull("parallel_min_mb") {
			o.ParallelMinMB = config.DefaultODParallelMinMB
		}
		if raw := r.str("aliases_json"); raw != "" {
			var al []string
			if err := json.Unmarshal([]byte(raw), &al); err != nil {
				w("aliases_json unreadable (%v); aliases dropped", err)
			}
			for _, a := range al {
				if a = strings.Trim(strings.ToLower(strings.TrimSpace(a)), "."); a != "" && !contains(o.Aliases, a) {
					o.Aliases = append(o.Aliases, a)
				}
			}
		}
		if u, err := url.Parse(o.Origin); err == nil && r.str("origin_host") != "" && !strings.EqualFold(u.Hostname(), r.str("origin_host")) {
			w("origin_host %q differs from the origin URL host %q; the URL is used", r.str("origin_host"), u.Hostname())
		}
		if r.i64("allow_insecure_origin") == 1 {
			o.AllowPrivateOrigin = true
			o.InsecureTLS = true
			w("allow_insecure_origin=1 mapped to allow_private_origin AND insecure_tls (both test-harness only) — turn them off unless really needed")
		}
		mode := r.str("ssl_mode")
		if mode == "" {
			mode = "auto"
		}
		if m, ok := sslModes[mode]; ok {
			o.TLS.Mode = m
		} else {
			w("unknown ssl_mode %q; tls.mode set to none", mode)
			o.TLS.Mode = "none"
		}
		if o.TLS.Mode == "manual" {
			o.TLS.Cert, o.TLS.Key = r.str("ssl_cert_path"), r.str("ssl_key_path")
		} else if r.str("ssl_cert_path") != "" || r.str("ssl_key_path") != "" {
			w("certificate paths ignored because ssl_mode is %q", mode)
		}
		if fn := r.str("filename"); fn != "" {
			w("nginx site file %q is replaced by the generated <nginx.conf_dir>/ondemand-%s.conf; remove the old site after cut-over", fn, id)
		}
		im.res.OnDemand.Mirrors = append(im.res.OnDemand.Mirrors, o)
	}
	return nil
}
