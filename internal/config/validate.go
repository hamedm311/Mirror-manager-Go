package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // timezone validation must not depend on the host's zoneinfo
	"unicode"
	"unicode/utf8"
)

// FieldError is one validation problem, located by file and field path
// (e.g. "mirrors.yaml: mirrors[3].upstreams[0]").
type FieldError struct {
	File string
	Path string
	Msg  string
}

func (e *FieldError) Error() string {
	if e.Path == "" {
		return e.File + ": " + e.Msg
	}
	return e.File + ": " + e.Path + ": " + e.Msg
}

// Allow-lists and patterns from docs/ARCHITECTURE.md.
var (
	idRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	hostnameRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	userRe     = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	uuidRe     = regexp.MustCompile(`^[0-9A-Fa-f]+(-[0-9A-Fa-f]+)*$`)
	webNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	originPath = regexp.MustCompile(`^[A-Za-z0-9._/~+-]*$`)

	// Categories of the public site.
	Categories = []string{"debian", "rhel", "independent", "security", "iso", "bsd", "app"}
	// HealthKinds are the freshness checkers of internal/health.
	HealthKinds = []string{"apt", "yum", "pacman", "bsd", "gentoo", "iso", "generic"}
	// ScriptDirs are the only directories a "script" profile may run from.
	ScriptDirs = []string{"/root", "/etc/mirrord/scripts"}
	// TLSModes for instant mirrors.
	TLSModes = []string{"none", "acme", "manual"}
)

// Ranges for instant-mirror limits (same bounds as the old panel form).
const (
	MaxODConcurrent   = 32
	MaxODFileMB       = 65536
	MaxODCacheMB      = 10485760
	MaxODFetchConns   = 16
	MaxODParallelMin  = 1024
	MaxODTTL          = 365 * day
	MaxDisplayNameLen = 120
)

type validator struct {
	errs []error
	file string
}

func (v *validator) add(path, format string, a ...any) {
	v.errs = append(v.errs, &FieldError{File: v.file, Path: path, Msg: fmt.Sprintf(format, a...)})
}

func (v *validator) check(path string, err error) {
	if err != nil {
		v.add(path, "%v", err)
	}
}

func checkAbsClean(p string) error {
	switch {
	case p == "":
		return errors.New("must not be empty")
	case !filepath.IsAbs(p):
		return fmt.Errorf("%q must be an absolute path", p)
	case filepath.Clean(p) != p:
		return fmt.Errorf("%q is not clean (want %q)", p, filepath.Clean(p))
	case strings.ContainsAny(p, "\x00\n\r\t"):
		return fmt.Errorf("%q contains control characters", p)
	}
	return nil
}

func checkRelClean(p string) error {
	switch {
	case p == "":
		return errors.New("must not be empty")
	case filepath.IsAbs(p):
		return fmt.Errorf("%q must be relative", p)
	case filepath.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../"):
		return fmt.Errorf("%q must be a clean relative path inside the mirror", p)
	case strings.ContainsAny(p, "\x00\n\r\t"):
		return fmt.Errorf("%q contains control characters", p)
	}
	return nil
}

func checkScriptPath(p string) error {
	if err := checkAbsClean(p); err != nil {
		return fmt.Errorf("script: %w", err)
	}
	for _, d := range ScriptDirs {
		if Under(p, d) {
			return nil
		}
	}
	return fmt.Errorf("script %q is not under an allowed directory %v", p, ScriptDirs)
}

// Under reports whether path is strictly inside dir, with separator semantics
// (/mnt2/x is not under /mnt). Both must be clean absolute paths.
func Under(path, dir string) bool {
	if dir == "/" {
		return path != "/" && strings.HasPrefix(path, "/")
	}
	return strings.HasPrefix(path, dir+"/")
}

// owned is a path claimed by a volume or mirror id.
type owned struct{ path, id string }

// overlap reports whether a and b are equal or one contains the other.
func overlap(a, b string) bool { return a == b || Under(a, b) || Under(b, a) }

func checkHostname(h string) error {
	if len(h) > 253 || !hostnameRe.MatchString(h) {
		return fmt.Errorf("%q is not a valid lowercase hostname", h)
	}
	return nil
}

func checkDisplayName(s string) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("must not be empty")
	}
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	if utf8.RuneCountInString(s) > MaxDisplayNameLen {
		return fmt.Errorf("longer than %d characters", MaxDisplayNameLen)
	}
	for _, r := range s {
		if r == '\u200c' || r == '\u200d' { // ZWNJ/ZWJ are needed in Persian text
			continue
		}
		if !unicode.IsPrint(r) {
			return fmt.Errorf("contains non-printable character %U", r)
		}
	}
	return nil
}

func checkURL(raw, scheme string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%q: %w", raw, err)
	}
	if u.Scheme != scheme || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q must be %s://host[:port]/path without credentials, query or fragment", raw, scheme)
	}
	if err := checkHostname(strings.ToLower(u.Hostname())); err != nil && net.ParseIP(u.Hostname()) == nil {
		return fmt.Errorf("%q: host %w", raw, err)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%q: bad port", raw)
		}
	}
	return nil
}

func (v *validator) intRange(path string, val, lo, hi int) {
	if val < lo || val > hi {
		v.add(path, "%d out of range %d..%d", val, lo, hi)
	}
}

func (v *validator) durMin(path string, d Duration, lo time.Duration) {
	if d.Duration < lo {
		v.add(path, "%s must be ≥ %s", FormatDuration(d.Duration), FormatDuration(lo))
	}
}

// Validate checks the whole configuration and returns every problem joined
// (nil if valid). Defaults must have been applied (Load does both).
func (c *Config) Validate() error {
	var all []error
	vols := map[string]Volume{}

	// ---- mirrord.yaml ----
	v := &validator{file: GlobalFileName}
	g := &c.Global
	for _, f := range []struct{ path, val string }{
		{"state_dir", g.StateDir}, {"run_dir", g.RunDir}, {"webroot", g.Webroot},
		{"rsync_bin", g.RsyncBin}, {"nginx_bin", g.NginxBin},
		{"site.data_file", g.Site.DataFile}, {"rsyncd.file", g.Rsyncd.File},
		{"rsyncd.pid_file", g.Rsyncd.PidFile}, {"nginx.conf_dir", g.Nginx.ConfDir},
		{"nginx.log_dir", g.Nginx.LogDir},
	} {
		v.check(f.path, checkAbsClean(f.val))
	}
	if g.Site.SignKey != "" {
		v.check("site.sign_key", checkAbsClean(g.Site.SignKey))
	}
	if g.SiteURL != "" {
		v.check("site_url", checkURL(g.SiteURL, "https"))
	}
	if g.RsyncURL != "" {
		if err := checkURL(g.RsyncURL, "rsync"); err != nil {
			v.check("rsync_url", err)
		} else if !strings.HasSuffix(g.RsyncURL, "/") {
			v.add("rsync_url", "%q must end with /", g.RsyncURL)
		}
	}
	if _, err := time.LoadLocation(g.Timezone); err != nil {
		v.add("timezone", "%q: %v", g.Timezone, err)
	}
	if !userRe.MatchString(g.PanelUser) {
		v.add("panel_user", "%q is not a valid user name", g.PanelUser)
	}
	if !userRe.MatchString(g.FetchUser) {
		v.add("fetch_user", "%q is not a valid user name", g.FetchUser)
	}
	v.intRange("limits.max_global", g.Limits.MaxGlobal, 1, 64)
	v.intRange("limits.max_per_volume", g.Limits.MaxPerVolume, 1, 64)
	v.intRange("limits.max_per_upstream", g.Limits.MaxPerUpstream, 1, 64)
	v.intRange("limits.max_attempts", g.Limits.MaxAttempts, 1, 10)
	v.durMin("limits.misfire_window", g.Limits.MisfireWindow, time.Minute)
	v.durMin("limits.stop_grace", g.Limits.StopGrace, time.Second)
	for i, b := range g.Limits.RetryBackoff {
		v.durMin(fmt.Sprintf("limits.retry_backoff[%d]", i), b, time.Minute)
	}
	v.durMin("retention.run_logs", g.Retention.RunLogs, day)
	v.durMin("retention.runs", g.Retention.Runs, day)
	v.durMin("retention.health_checks", g.Retention.HealthChecks, day)
	v.durMin("retention.samples", g.Retention.Samples, day)
	v.intRange("retention.backups", g.Retention.Backups, 1, 365)
	v.durMin("health.interval", g.Health.Interval, time.Minute)
	v.durMin("notify.dedup_window", g.Notify.DedupWindow, time.Minute)
	v.durMin("nginx.proxy_read_timeout", g.Nginx.ProxyReadTimeout, time.Second)
	if _, _, err := SplitAddr(g.Nginx.FetcherAddr); err != nil {
		v.add("nginx.fetcher_addr", "%v", err)
	}
	if t := g.Notify.Telegram; t != nil {
		v.check("notify.telegram.token_file", checkAbsClean(t.TokenFile))
		if len(t.ChatIDs) == 0 {
			v.add("notify.telegram.chat_ids", "at least one chat id is required")
		}
	}
	if s := g.Notify.SMTP; s != nil {
		v.check("notify.smtp.host", checkHostname(s.Host))
		v.intRange("notify.smtp.port", s.Port, 1, 65535)
		if s.Username != "" || s.PasswordFile != "" {
			v.check("notify.smtp.password_file", checkAbsClean(s.PasswordFile))
		}
		if !looksLikeEmail(s.From) {
			v.add("notify.smtp.from", "%q is not an e-mail address", s.From)
		}
		if len(s.To) == 0 {
			v.add("notify.smtp.to", "at least one recipient is required")
		}
		for i, to := range s.To {
			if !looksLikeEmail(to) {
				v.add(fmt.Sprintf("notify.smtp.to[%d]", i), "%q is not an e-mail address", to)
			}
		}
	}
	var mounts []owned
	for i, vol := range g.Volumes {
		p := fmt.Sprintf("volumes[%d]", i)
		if !idRe.MatchString(vol.ID) {
			v.add(p+".id", "%q must match %s", vol.ID, idRe)
		} else if _, dup := vols[vol.ID]; dup {
			v.add(p+".id", "duplicate volume id %q", vol.ID)
		} else {
			vols[vol.ID] = vol
		}
		if err := checkAbsClean(vol.Mount); err != nil {
			v.check(p+".mount", err)
		} else if vol.Mount == "/" {
			v.add(p+".mount", "the root filesystem cannot be a mirror volume")
		} else {
			for _, o := range mounts {
				if overlap(o.path, vol.Mount) {
					v.add(p+".mount", "%q overlaps volume %q (%s)", vol.Mount, o.id, o.path)
				}
			}
			mounts = append(mounts, owned{vol.Mount, vol.ID})
		}
		if vol.UUID != "" && (len(vol.UUID) > 64 || !uuidRe.MatchString(vol.UUID)) {
			v.add(p+".uuid", "%q is not a filesystem UUID (leave empty to skip the check)", vol.UUID)
		}
		if vol.MinFree < 0 {
			v.add(p+".min_free", "must not be negative")
		}
		v.intRange(p+".warn_pct", vol.WarnPct, 1, 99)
		v.intRange(p+".crit_pct", vol.CritPct, 1, 100)
		if vol.CritPct <= vol.WarnPct {
			v.add(p+".crit_pct", "%d must be greater than warn_pct %d", vol.CritPct, vol.WarnPct)
		}
	}
	all = append(all, v.errs...)

	// ---- mirrors.yaml ----
	v = &validator{file: MirrorsFileName}
	ids, webNames := map[string]int{}, map[string]int{}
	var paths []owned
	for i, m := range c.Mirrors {
		p := fmt.Sprintf("mirrors[%d]", i)
		if !idRe.MatchString(m.ID) {
			v.add(p+".id", "%q must match %s", m.ID, idRe)
		} else if j, dup := ids[m.ID]; dup {
			v.add(p+".id", "duplicate id %q (also mirrors[%d])", m.ID, j)
		} else {
			ids[m.ID] = i
		}
		if err := checkDisplayName(m.Name); err != nil {
			v.add(p+".name", "%v", err)
		}
		if !slices.Contains(Categories, m.Category) {
			v.add(p+".category", "%q must be one of %v", m.Category, Categories)
		}
		vol, volOK := vols[m.Volume]
		if !volOK {
			v.add(p+".volume", "unknown volume %q", m.Volume)
		}
		if err := checkAbsClean(m.Path); err != nil {
			v.check(p+".path", err)
		} else {
			if volOK && !Under(m.Path, vol.Mount) {
				v.add(p+".path", "%q is not under volume %s mount %s", m.Path, vol.ID, vol.Mount)
			}
			if overlap(m.Path, g.Webroot) {
				v.add(p+".path", "%q overlaps the webroot %s", m.Path, g.Webroot)
			}
			for _, o := range paths {
				if overlap(o.path, m.Path) {
					v.add(p+".path", "%q overlaps mirror %q (%s)", m.Path, o.id, o.path)
				}
			}
			paths = append(paths, owned{m.Path, m.ID})
		}
		prof, profOK := profiles[m.Profile]
		if !profOK {
			v.add(p+".profile", "unknown profile %q (one of %v)", m.Profile, ProfileNames())
		}
		if len(m.Upstreams) == 0 && profOK && !prof.Script {
			v.add(p+".upstreams", "at least one upstream is required")
		}
		seenUp := map[string]bool{}
		for j, u := range m.Upstreams {
			up := fmt.Sprintf("%s.upstreams[%d]", p, j)
			switch {
			case strings.HasPrefix(u, "https://"):
				v.add(up, "%q: https upstreams are only allowed for instant mirrors (ondemand.yaml)", u)
			case !rsyncUpstreamRe.MatchString(u):
				v.add(up, "%q must match %s", u, rsyncUpstreamRe)
			case seenUp[u]:
				v.add(up, "duplicate upstream %q", u)
			}
			seenUp[u] = true
		}
		if _, err := ParseSchedule(m.Schedule); err != nil {
			v.add(p+".schedule", "%v", err)
		}
		if profOK && prof.Script {
			v.check(p+".script", checkScriptPath(m.Script))
			if len(m.Excludes) > 0 {
				v.add(p+".excludes", "not supported by profile script")
			}
			if m.Bwlimit != 0 {
				v.add(p+".bwlimit", "not supported by profile script")
			}
		} else if m.Script != "" {
			v.add(p+".script", "only allowed with profile script")
		}
		for j, x := range m.Excludes {
			if !excludeRe.MatchString(x) {
				v.add(fmt.Sprintf("%s.excludes[%d]", p, j), "%q must match %s", x, excludeRe)
			}
		}
		if profOK && !prof.Allows(m.Delete) {
			v.add(p+".delete", "%q not allowed by profile %s (allowed: %v)", m.Delete, prof.Name, prof.AllowedDelete)
		}
		if m.Bwlimit < 0 || (m.Bwlimit > 0 && m.Bwlimit < 1024) {
			v.add(p+".bwlimit", "%s must be 0 (unlimited) or ≥ 1K", m.Bwlimit)
		}
		v.durMin(p+".timeout", m.Timeout, time.Minute)
		v.durMin(p+".io_timeout", m.IOTimeout, time.Second)
		if m.IOTimeout.Duration%time.Second != 0 {
			v.add(p+".io_timeout", "%s must be whole seconds", m.IOTimeout)
		}
		if m.IOTimeout.Duration > m.Timeout.Duration {
			v.add(p+".io_timeout", "%s exceeds timeout %s", m.IOTimeout, m.Timeout)
		}
		v.intRange(p+".priority", m.Priority, 1, 99)
		if m.LegacyLock != "" {
			v.check(p+".legacy_lock", checkAbsClean(m.LegacyLock))
		}
		if m.Trace != nil {
			v.check(p+".trace.file", checkRelClean(m.Trace.File))
			v.check(p+".trace.hostname", checkHostname(m.Trace.Hostname))
		}
		if !slices.Contains(HealthKinds, m.Health.Kind) {
			v.add(p+".health.kind", "%q must be one of %v", m.Health.Kind, HealthKinds)
		}
		if m.Health.Sentinel != "" {
			v.check(p+".health.sentinel", checkRelClean(m.Health.Sentinel))
		}
		if m.Health.MaxAge.Duration != 0 { // zero only when the schedule is invalid (reported above)
			v.durMin(p+".health.max_age", m.Health.MaxAge, time.Hour)
		}
		if !webNameRe.MatchString(m.WebName) {
			v.add(p+".web_name", "%q must match %s", m.WebName, webNameRe)
		} else if slices.ContainsFunc(ReservedWebNames, func(r string) bool { return strings.EqualFold(r, m.WebName) }) {
			v.add(p+".web_name", "%q is reserved for the public site itself (%v)", m.WebName, ReservedWebNames)
		} else if j, dup := webNames[m.WebName]; dup {
			v.add(p+".web_name", "duplicate web_name %q (also mirrors[%d])", m.WebName, j)
		} else {
			webNames[m.WebName] = i
		}
	}
	all = append(all, v.errs...)

	// ---- ondemand.yaml ----
	v = &validator{file: OnDemandFileName}
	odIDs, domains := map[string]int{}, map[string]string{}
	var roots []owned
	for i, o := range c.OnDemand {
		p := fmt.Sprintf("mirrors[%d]", i)
		if !idRe.MatchString(o.ID) {
			v.add(p+".id", "%q must match %s", o.ID, idRe)
		} else if j, dup := odIDs[o.ID]; dup {
			v.add(p+".id", "duplicate id %q (also mirrors[%d])", o.ID, j)
		} else {
			odIDs[o.ID] = i
		}
		for j, d := range append([]string{o.Domain}, o.Aliases...) {
			dp := p + ".domain"
			if j > 0 {
				dp = fmt.Sprintf("%s.aliases[%d]", p, j-1)
			}
			if err := checkHostname(d); err != nil {
				v.add(dp, "%v", err)
				continue
			}
			if other, dup := domains[d]; dup {
				v.add(dp, "%q is already used by %s", d, other)
			}
			domains[d] = o.ID
		}
		originScheme := "https"
		if o.InsecureTLS && strings.HasPrefix(o.Origin, "http://") {
			// old allow_insecure_origin: plain-http origins were allowed with it
			originScheme = "http"
		}
		if err := checkURL(o.Origin, originScheme); err != nil {
			v.add(p+".origin", "%v", err)
		} else if u, _ := url.Parse(o.Origin); !originPath.MatchString(u.Path) || strings.Contains(u.Path, "..") {
			v.add(p+".origin", "%q has unsafe characters in its path", o.Origin)
		}
		for j, h := range o.RedirectHosts {
			v.check(fmt.Sprintf("%s.redirect_hosts[%d]", p, j), checkHostname(h))
		}
		if err := checkAbsClean(o.Root); err != nil {
			v.check(p+".root", err)
		} else {
			inVol := false
			for _, vol := range g.Volumes {
				inVol = inVol || Under(o.Root, vol.Mount)
			}
			if !inVol {
				v.add(p+".root", "%q is not under any volume mount", o.Root)
			}
			for _, m := range paths {
				if overlap(m.path, o.Root) {
					v.add(p+".root", "%q overlaps synced mirror %q (%s)", o.Root, m.id, m.path)
				}
			}
			if overlap(o.Root, g.Webroot) {
				v.add(p+".root", "%q overlaps the webroot %s", o.Root, g.Webroot)
			}
			for _, r := range roots {
				if overlap(r.path, o.Root) {
					v.add(p+".root", "%q overlaps instant mirror %q (%s)", o.Root, r.id, r.path)
				}
			}
			roots = append(roots, owned{o.Root, o.ID})
		}
		if o.TTL.Duration < 0 || o.TTL.Duration > MaxODTTL {
			v.add(p+".ttl", "%s out of range 0..365d", o.TTL)
		}
		if o.StaleGrace.Duration < 0 || o.StaleGrace.Duration > MaxODTTL {
			v.add(p+".stale_grace", "%s out of range 0..365d", o.StaleGrace)
		}
		v.intRange(p+".max_concurrent", o.MaxConcurrent, 1, MaxODConcurrent)
		v.intRange(p+".max_file_mb", o.MaxFileMB, 1, MaxODFileMB)
		v.intRange(p+".max_cache_mb", o.MaxCacheMB, 0, MaxODCacheMB)
		v.intRange(p+".fetch_connections", o.FetchConnections, 1, MaxODFetchConns)
		v.intRange(p+".parallel_min_mb", o.ParallelMinMB, 0, MaxODParallelMin)
		switch o.TLS.Mode {
		case "none":
			if o.TLS.Cert != "" || o.TLS.Key != "" {
				v.add(p+".tls", "cert/key must be empty when mode is none")
			}
		case "manual":
			v.check(p+".tls.cert", checkAbsClean(o.TLS.Cert))
			v.check(p+".tls.key", checkAbsClean(o.TLS.Key))
		case "acme":
			if o.TLS.Cert != "" {
				v.check(p+".tls.cert", checkAbsClean(o.TLS.Cert))
			}
			if o.TLS.Key != "" {
				v.check(p+".tls.key", checkAbsClean(o.TLS.Key))
			}
			if (o.TLS.Cert == "") != (o.TLS.Key == "") {
				v.add(p+".tls", "cert and key must be set together")
			}
		default:
			v.add(p+".tls.mode", "%q must be one of %v", o.TLS.Mode, TLSModes)
		}
	}
	all = append(all, v.errs...)
	return errors.Join(all...)
}

func looksLikeEmail(s string) bool {
	at := strings.LastIndexByte(s, '@')
	return at > 0 && at < len(s)-1 && !strings.ContainsAny(s, " \t\r\n<>,;\"") && checkHostname(strings.ToLower(s[at+1:])) == nil
}

// ReservedWebNames are the top-level webroot names the public site
// (internal/site) writes: its pages, data files, assets and the directory of
// every non-default language ("en"). A mirror's web_name must not use them.
var ReservedWebNames = []string{
	"index.html", "about", "status", "status.json", "mirrors.json", "robots.txt", "sitemap.xml",
	"setup.sh", "setup.sh.sha256", "setup.sh.minisig", "assets", "en",
}

// VolumeByID returns the volume with the given id.
func (g Global) VolumeByID(id string) (Volume, bool) {
	for _, v := range g.Volumes {
		if v.ID == id {
			return v, true
		}
	}
	return Volume{}, false
}

// MirrorByID returns the mirror with the given id.
func (c *Config) MirrorByID(id string) (Mirror, bool) {
	for _, m := range c.Mirrors {
		if m.ID == id {
			return m, true
		}
	}
	return Mirror{}, false
}
