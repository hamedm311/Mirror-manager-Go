package legacy

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver" // registers "sqlite3"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Result is the converted configuration plus everything that could not be
// represented exactly.
type Result struct {
	Mirrors  config.MirrorsFile
	OnDemand config.OnDemandFile
	Volumes  []config.Volume // for the volumes: block of mirrord.yaml
	Warnings []string
}

func (r *Result) warn(format string, a ...any) {
	r.Warnings = append(r.Warnings, fmt.Sprintf(format, a...))
}

// openRO opens the old database strictly read-only (SQLite URI mode=ro).
func openRO(dbPath string) (*sql.DB, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("legacy db path: %w", err)
	}
	if st, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("legacy db: %w", err)
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("legacy db %s is not a regular file", abs)
	}
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro"}).String()
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open legacy db: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Import reads the old database at dbPath (read-only) and converts it.
func Import(dbPath string) (*Result, error) {
	db, err := openRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	im := &importer{db: db, res: &Result{}}
	if err := im.run(); err != nil {
		return nil, err
	}
	return im.res, nil
}

type row map[string]any

func (r row) str(k string) string {
	switch v := r[k].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (r row) i64(k string) int64 {
	switch v := r[k].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	case []byte:
		n, _ := strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
		return n
	}
	return 0
}

func (r row) f64(k string) float64 {
	switch v := r[k].(type) {
	case int64:
		return float64(v)
	case float64:
		return v
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f
	}
	return 0
}

func (r row) isNull(k string) bool { return r[k] == nil }

type importer struct {
	db  *sql.DB
	res *Result
	// runOnce counts schedules with the old default misfire_policy run_once.
	runOnce int
}

func (im *importer) columns(table string) (map[string]bool, error) {
	rows, err := im.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", table, err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("inspect %s: %w", table, err)
		}
		cols[n] = true
	}
	return cols, rows.Err()
}

// selectRows reads the wanted columns of table (absent columns read as NULL).
// It returns (nil, false, nil) if the table does not exist.
func (im *importer) selectRows(table string, want []string, order string) ([]row, bool, error) {
	have, err := im.columns(table)
	if err != nil {
		return nil, false, err
	}
	if len(have) == 0 {
		return nil, false, nil
	}
	exprs := make([]string, len(want))
	for i, c := range want {
		if have[c] {
			exprs[i] = `"` + c + `"`
		} else {
			exprs[i] = `NULL AS "` + c + `"`
		}
	}
	q := `SELECT ` + strings.Join(exprs, ", ") + ` FROM "` + table + `"`
	if order != "" {
		q += " ORDER BY " + order
	}
	rows, err := im.db.Query(q)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", table, err)
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		vals := make([]any, len(want))
		ptrs := make([]any, len(want))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, true, fmt.Errorf("read %s: %w", table, err)
		}
		r := row{}
		for i, c := range want {
			r[c] = vals[i]
		}
		out = append(out, r)
	}
	return out, true, rows.Err()
}

func (im *importer) run() error {
	if err := im.volumes(); err != nil {
		return err
	}
	if err := im.mirrors(); err != nil {
		return err
	}
	return im.ondemand()
}

var nonID = regexp.MustCompile(`[^a-z0-9-]+`)

// sanitizeID turns an old name into a mirrord id (^[a-z0-9][a-z0-9-]{0,62}$).
func sanitizeID(s string) string {
	id := nonID.ReplaceAllString(strings.ToLower(s), "-")
	for strings.Contains(id, "--") {
		id = strings.ReplaceAll(id, "--", "-")
	}
	id = strings.Trim(id, "-")
	if len(id) > 63 {
		id = strings.TrimRight(id[:63], "-")
	}
	if id == "" {
		id = "unnamed"
	}
	return id
}

const (
	oldDefaultWarnFree = 1099511627776
	oldDefaultCritFree = 536870912000
)

func (im *importer) volumes() error {
	rows, ok, err := im.selectRows("storage_locations",
		[]string{"path", "fs_uuid", "expected_mounted", "max_concurrent", "min_free_bytes",
			"warn_pct", "crit_pct", "warn_free_bytes", "crit_free_bytes", "is_active"}, "id")
	if err != nil {
		return err
	}
	if !ok {
		im.res.warn("table storage_locations missing: volumes must be written by hand in mirrord.yaml")
		return nil
	}
	ids := map[string]bool{}
	for _, r := range rows {
		p := path.Clean(r.str("path"))
		id := sanitizeID(strings.ReplaceAll(strings.Trim(p, "/"), "/", "-"))
		for base, n := id, 2; ids[id]; n++ {
			id = fmt.Sprintf("%s-%d", base, n)
		}
		ids[id] = true
		v := config.Volume{ID: id, Mount: p, MinFree: config.Size(r.i64("min_free_bytes"))}
		if r.isNull("min_free_bytes") {
			v.MinFree = 0 // default (50G) applies
		}
		if u := r.str("fs_uuid"); u != "" {
			if config.ValidUUID(u) {
				v.UUID = u
			} else {
				im.res.warn("volume %s: fs_uuid %q is not a filesystem UUID; left empty", id, u)
			}
		} else {
			im.res.warn("volume %s: no fs_uuid recorded; set uuid by hand (findmnt -no UUID %s)", id, p)
		}
		for _, f := range []struct {
			col string
			dst *int
		}{{"warn_pct", &v.WarnPct}, {"crit_pct", &v.CritPct}} {
			if r.isNull(f.col) {
				continue
			}
			x := r.f64(f.col)
			*f.dst = int(math.Round(x))
			if float64(*f.dst) != x {
				im.res.warn("volume %s: %s %v rounded to %d", id, f.col, x, *f.dst)
			}
		}
		if n := r.i64("max_concurrent"); n > 1 {
			im.res.warn("volume %s: max_concurrent=%d is now global (mirrord.yaml limits.max_per_volume)", id, n)
		}
		if (!r.isNull("warn_free_bytes") && r.i64("warn_free_bytes") != oldDefaultWarnFree) ||
			(!r.isNull("crit_free_bytes") && r.i64("crit_free_bytes") != oldDefaultCritFree) {
			im.res.warn("volume %s: absolute free-space alert thresholds (warn_free_bytes/crit_free_bytes) are not supported; only warn_pct/crit_pct and min_free", id)
		}
		if !r.isNull("is_active") && r.i64("is_active") == 0 {
			im.res.warn("volume %s: was inactive in the old system; imported anyway", id)
		}
		if !r.isNull("expected_mounted") && r.i64("expected_mounted") == 0 {
			im.res.warn("volume %s: expected_mounted=0 is not supported; mirrord always requires a real mount", id)
		}
		im.res.Volumes = append(im.res.Volumes, v)
	}
	return nil
}

// volumeFor returns the id of the volume whose mount contains p (longest match).
func (im *importer) volumeFor(p string) string {
	best, bestLen := "", -1
	for _, v := range im.res.Volumes {
		if config.Under(p, v.Mount) && len(v.Mount) > bestLen {
			best, bestLen = v.ID, len(v.Mount)
		}
	}
	return best
}

var (
	categoryOf = map[string]string{"apt": "debian", "yum": "rhel", "pacman": "independent",
		"gentoo": "independent", "bsd": "bsd", "iso": "iso", "app": "app", "other": "app"}
	healthOf = map[string]string{"apt": "apt", "yum": "yum", "pacman": "pacman", "gentoo": "gentoo",
		"bsd": "bsd", "iso": "iso"}
	daemonSrcRe = regexp.MustCompile(`^(?:rsync://)?([A-Za-z0-9.-]+)::([A-Za-z0-9._/~+-]*)$`)
)

// convertSource maps the old source forms to rsync:// URLs.
func convertSource(src string) (string, bool) {
	if m := daemonSrcRe.FindStringSubmatch(src); m != nil {
		return "rsync://" + m[1] + "/" + m[2], true
	}
	return src, false
}

var mirrorCols = []string{"id", "name", "display_name", "repo_type", "validator", "status",
	"webroot_symlink", "description", "distribution", "distribution_version", "official"}

var taskCols = []string{"id", "mirror_id", "name", "adapter_type", "enabled", "source", "destination",
	"flags_json", "excludes_json", "delete_policy", "script_path", "extra_args_json", "lock_resource",
	"legacy_lock_path", "trace_file_rel", "timeout_sec", "bwlimit_kbps", "concurrency_group",
	"priority", "health_after_sync"}

var schedCols = []string{"task_id", "kind", "cron_expr", "tz", "stagger_sec", "misfire_policy",
	"max_attempts", "retry_backoff_json", "enabled", "paused"}

func (im *importer) mirrors() error {
	mrows, ok, err := im.selectRows("mirrors", mirrorCols, "id")
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("legacy db has no mirrors table (is this the old mirror-manager DB?)")
	}
	trows, ok, err := im.selectRows("sync_tasks", taskCols, "id")
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("legacy db has no sync_tasks table")
	}
	srows, ok, err := im.selectRows("schedules", schedCols, "id")
	if err != nil {
		return err
	}
	if !ok {
		im.res.warn("table schedules missing: every mirror needs a schedule set by hand")
	}
	sched := map[int64]row{}
	for _, s := range srows {
		sched[s.i64("task_id")] = s
	}
	endpoints, err := im.endpoints()
	if err != nil {
		return err
	}
	tasksOf := map[int64][]row{}
	for _, t := range trows {
		tasksOf[t.i64("mirror_id")] = append(tasksOf[t.i64("mirror_id")], t)
	}
	siteMeta := 0
	usedIDs := map[string]bool{}
	for _, mr := range mrows {
		name := mr.str("name")
		if mr.str("description") != "" || mr.i64("official") != 0 || mr.str("distribution") != "" {
			siteMeta++
		}
		tasks := tasksOf[mr.i64("id")]
		if len(tasks) == 0 {
			im.res.warn("mirror %q has no sync task (tracking only); not imported", name)
			continue
		}
		for ti, t := range tasks {
			base := name
			if ti > 0 {
				base = name + "-" + t.str("name")
			}
			id := sanitizeID(base)
			for b, n := id, 2; usedIDs[id]; n++ {
				id = fmt.Sprintf("%s-%d", b, n)
			}
			usedIDs[id] = true
			if id != base {
				im.res.warn("mirror %q task %q: id becomes %q", name, t.str("name"), id)
			}
			m, ok := im.convertTask(id, mr, t, sched, endpoints)
			if ok {
				im.res.Mirrors.Mirrors = append(im.res.Mirrors.Mirrors, m)
			}
		}
	}
	if im.runOnce > 0 {
		im.res.warn("%d schedules use misfire_policy run_once: the old scheduler ran a missed fire once on restart however late it was; "+
			"mirrord runs it only within limits.misfire_window (default 30m) and skips older ones (logged \"schedule missed\"). "+
			"Set limits.misfire_window in mirrord.yaml (e.g. 12h for the 12-hourly mirrors) to keep the old catch-up after an outage", im.runOnce)
	}
	if siteMeta > 0 {
		im.res.warn("%d mirrors have site metadata (distribution, version, description, official flag) that is not part of mirrors.yaml; move it to site.yaml", siteMeta)
	}
	return nil
}

type endpointInfo struct{ https, rsync bool }

func (im *importer) endpoints() (map[int64]endpointInfo, error) {
	rows, ok, err := im.selectRows("public_endpoints", []string{"mirror_id", "served_by", "status"}, "id")
	if err != nil || !ok {
		return nil, err
	}
	out := map[int64]endpointInfo{}
	for _, r := range rows {
		if r.str("status") != "published" {
			continue
		}
		e := out[r.i64("mirror_id")]
		switch r.str("served_by") {
		case "nginx":
			e.https = true
		case "rsyncd":
			e.rsync = true
		}
		out[r.i64("mirror_id")] = e
	}
	return out, nil
}

func decodeJSONList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []string
	err := json.Unmarshal([]byte(raw), &out)
	return out, err
}

func (im *importer) convertTask(id string, mr, t row, scheds map[int64]row, eps map[int64]endpointInfo) (config.Mirror, bool) {
	w := func(format string, a ...any) { im.res.warn("mirror %s: "+format, append([]any{id}, a...)...) }
	if at := t.str("adapter_type"); at != "rsync" && at != "shell-script" {
		w("adapter %q has no mirrord equivalent; not imported", at)
		return config.Mirror{}, false
	}
	repo := mr.str("repo_type")
	m := config.Mirror{
		ID:         id,
		Name:       mr.str("display_name"),
		Category:   categoryOf[repo],
		Path:       path.Clean(strings.TrimRight(t.str("destination"), "/")),
		LegacyLock: t.str("legacy_lock_path"),
		Priority:   int(t.i64("priority")),
	}
	if m.Name == "" {
		m.Name = mr.str("name")
	}
	if m.Category == "" {
		m.Category = "app"
		w("unknown repo_type %q; category set to app", repo)
	}
	if m.Category == "debian" && strings.Contains(id, "security") {
		m.Category = "security"
	}
	if v := mr.str("validator"); slices.Contains(config.HealthKinds, v) && v != "generic" {
		m.Health.Kind = v
	} else if k, ok := healthOf[repo]; ok {
		m.Health.Kind = k
	} else {
		m.Health.Kind = "generic"
		w("health kind generic: without health.sentinel the old fallback file set is searched (Release, repomd.xml, SHA256SUMS, ls-lR.gz, *.db, ...)")
	}
	m.Volume = im.volumeFor(m.Path)
	if m.Volume == "" {
		w("destination %s is not under any storage location; set volume by hand", m.Path)
	}
	if s := t.i64("timeout_sec"); s > 0 {
		m.Timeout = config.Duration{Duration: time.Duration(s) * time.Second}
	}
	if m.Priority < 1 || m.Priority > 99 {
		w("priority %d out of range; default 9 used", m.Priority)
		m.Priority = 0
	}
	if kb := t.i64("bwlimit_kbps"); kb > 0 {
		m.Bwlimit = config.Size(kb * 1024)
	}
	if web := mr.str("webroot_symlink"); web != "" {
		if b := filepath.Base(web); b != id {
			m.WebName = b
		}
		m.Publish.HTTPS = true
	}
	if e, ok := eps[mr.i64("id")]; ok {
		m.Publish.HTTPS = m.Publish.HTTPS || e.https
		m.Publish.RsyncModule = e.rsync
	}
	if tr := t.str("trace_file_rel"); tr != "" {
		if filepath.IsAbs(tr) {
			if config.Under(tr, m.Path) {
				tr = strings.TrimPrefix(tr, m.Path+"/")
			} else {
				w("trace file %s is outside the mirror; dropped", tr)
				tr = ""
			}
		}
		if tr != "" {
			// The old worker used trace_file_rel both as the health sentinel and
			// as a file it overwrote with `date -u` after every successful sync.
			// Only a Debian-style own trace (<...>/trace/<this mirror's FQDN>)
			// stays a trace; an upstream file (Release, TIME, ls-lR.gz,
			// project/trace/master, ...) becomes the health sentinel only, so
			// mirrord never overwrites upstream content.
			if trace := OwnTrace(tr); trace != nil {
				m.Trace = trace
			} else {
				m.Health.Sentinel = tr
				w("trace_file_rel %s is an upstream file: used as health.sentinel only (the old worker overwrote it with a date after every sync; mirrord does not)", tr)
			}
		}
	}

	// enabled = mirror active && task enabled && schedule enabled
	status := mr.str("status")
	m.Enabled = status != "disabled" && t.i64("enabled") == 1
	if status == "paused" {
		w("was paused in the old system; pause it again with `mirrord ctl pause %s`", id)
	}
	s, hasSched := scheds[t.i64("id")]
	switch {
	case !hasSched:
		w("has no schedule; set schedule by hand (mirror disabled)")
		m.Enabled = false
	default:
		m.Enabled = m.Enabled && s.i64("enabled") == 1
		im.convertSchedule(&m, s, w)
	}
	if t.i64("health_after_sync") == 1 {
		w("health_after_sync is always on in mirrord (health is re-checked after each run by the agent)")
	}
	if g := t.str("concurrency_group"); g != "" {
		w("concurrency_group %q is not supported; per-volume/upstream limits apply", g)
	}
	if lr := t.str("lock_resource"); lr != "" && lr != "path:"+t.str("destination") && lr != "path:"+m.Path {
		w("lock group %q replaced by mirrord's per-mirror flock and per-volume limiter", lr)
	}

	switch t.str("adapter_type") {
	case "rsync":
		if !im.convertRsync(&m, t, w) {
			m.Enabled = false
		}
	case "shell-script":
		m.Profile = "script"
		m.Script = t.str("script_path")
		if src, conv := convertSource(t.str("source")); strings.HasPrefix(src, "rsync://") {
			m.Upstreams = []string{src}
			if conv {
				w("source %q written as %q", t.str("source"), src)
			}
		}
		var extra map[string]any
		if raw := t.str("extra_args_json"); raw != "" && raw != "{}" {
			if err := json.Unmarshal([]byte(raw), &extra); err != nil {
				w("extra_args_json unreadable: %v", err)
			}
		}
		if mk, _ := extra["stale_marker_name"].(string); mk != "" {
			w("stale marker cleanup (%q) of the old shell-script adapter is not supported; the script must remove its own marker", mk)
			delete(extra, "stale_marker_name")
		}
		if len(extra) > 0 {
			w("script extra args %v are not supported", extra)
		}
		w("script %s was run as `/bin/sh %s`; mirrord executes it directly, so it must be executable and start with a shebang", m.Script, m.Script)
	}
	return m, true
}

var defaultBackoff = []string{"15m", "60m"}

func (im *importer) convertSchedule(m *config.Mirror, s row, w func(string, ...any)) {
	kind, expr := s.str("kind"), strings.TrimSpace(s.str("cron_expr"))
	switch {
	case kind == "cron":
	case expr != "":
		w("schedule kind %q converted to its cron expression %q", kind, expr)
	default:
		w("schedule kind %q has no cron expression; set schedule by hand (mirror disabled)", kind)
		m.Enabled = false
	}
	m.Schedule = expr
	if expr != "" {
		if _, err := config.ParseSchedule(expr); err != nil {
			w("schedule invalid: %v (mirror disabled)", err)
			m.Enabled = false
		}
	}
	if tz := s.str("tz"); tz != "" && tz != "UTC" {
		w("schedule timezone was %s; mirrord schedules are UTC, convert %q by hand (mirror disabled)", tz, expr)
		m.Enabled = false
	}
	if st := s.i64("stagger_sec"); st != 0 {
		// The old scheduler's tick() never read stagger_sec: the fires were
		// exactly the cron expression's, so nothing is to be folded in.
		w("stagger_sec=%d ignored (the old scheduler never applied it either; the cron expression is kept as is)", st)
	}
	switch mp := s.str("misfire_policy"); mp {
	case "", "run_once":
		im.runOnce++ // one summary warning (see mirrors)
	case "skip":
		w("misfire_policy \"skip\": the old scheduler dropped fires later than its 30 min window; mirrord does the same with limits.misfire_window (global)")
	default:
		w("misfire_policy %q is not supported; mirrord runs a missed fire only within limits.misfire_window (global) and skips older ones", mp)
	}
	if ma := s.i64("max_attempts"); !s.isNull("max_attempts") && ma != 2 {
		w("max_attempts=%d is global in mirrord (limits.max_attempts)", ma)
	}
	if raw := s.str("retry_backoff_json"); raw != "" {
		if b, err := decodeJSONList(raw); err != nil || !slices.Equal(b, defaultBackoff) {
			w("retry_backoff %s is global in mirrord (limits.retry_backoff)", raw)
		}
	}
	if s.i64("paused") == 1 {
		w("schedule was paused; pause the mirror with `mirrord ctl pause %s`", m.ID)
	}
}

// convertRsync maps the old flags/excludes/source onto a profile. It returns
// false when the result does not reproduce the old command (mirror must stay disabled).
func (im *importer) convertRsync(m *config.Mirror, t row, w func(string, ...any)) bool {
	exact := true
	src, conv := convertSource(t.str("source"))
	switch {
	case conv:
		w("source %q written as %q", t.str("source"), src)
	case strings.HasPrefix(src, "/"):
		w("local source %q is not supported (test-only in the old system)", src)
		exact = false
	}
	m.Upstreams = []string{src}

	excl, err := decodeJSONList(t.str("excludes_json"))
	if err != nil {
		w("excludes_json unreadable: %v", err)
		exact = false
	}
	flags, err := decodeJSONList(t.str("flags_json"))
	if err != nil {
		w("flags_json unreadable: %v", err)
		exact = false
	}
	mt := MatchFlags(flags)
	excl = append(excl, mt.Excludes...)
	for _, x := range excl {
		if config.ValidExclude(x) {
			m.Excludes = append(m.Excludes, x)
		} else {
			w("exclude %q is outside the allowed pattern charset; dropped", x)
			exact = false
		}
	}
	if mt.IOTimeout > 0 {
		m.IOTimeout = config.Duration{Duration: mt.IOTimeout}
	} else {
		w("old flags had no --timeout; mirrord always passes --timeout=%d", int(config.DefaultIOTimeout/time.Second))
	}
	if mt.BwlimitKiB > 0 {
		m.Bwlimit = config.Size(mt.BwlimitKiB * 1024)
	}
	if mt.Profile == "" {
		w("rsync flags %q match no profile; set to rsync-archive and disabled — review by hand", flags)
		m.Profile = "rsync-archive"
		return false
	}
	m.Profile = mt.Profile
	m.Delete = mt.Delete
	if m.Trace != nil {
		w("trace %s is now excluded from deletion (--exclude=/%s)", m.Trace.File, m.Trace.File)
	}
	return exact
}

// OwnTrace returns the mirror's own Debian-style trace for an old
// trace_file_rel of the form <...>/trace/<FQDN>, or nil when the path names an
// upstream file that may only serve as the health sentinel.
func OwnTrace(rel string) *config.Trace {
	base := filepath.Base(rel)
	if filepath.Base(filepath.Dir(rel)) == "trace" && config.ValidHostname(base) {
		return &config.Trace{File: rel, Hostname: base}
	}
	return nil
}

// Match is the result of MatchFlags.
type Match struct {
	Profile    string        // "" when no profile reproduces the flags
	Delete     string        // delete mode
	IOTimeout  time.Duration // from --timeout=N (0 if absent)
	BwlimitKiB int64         // from --bwlimit=N
	Excludes   []string      // --exclude=X found among the flags
	Rest       []string      // flags left after removing the above
}

// MatchFlags finds the profile whose fixed flags equal the old flag list once
// --stats, --timeout, --bwlimit, --exclude and the delete token are taken out.
// legacy-* profiles are preferred (they are listed first).
func MatchFlags(flags []string) Match {
	var mt Match
	mt.Delete = config.DeleteNone
	for _, f := range flags {
		switch {
		case f == "--stats":
		case strings.HasPrefix(f, "--timeout="):
			if n, err := strconv.Atoi(strings.TrimPrefix(f, "--timeout=")); err == nil && n > 0 {
				mt.IOTimeout = time.Duration(n) * time.Second
			} else {
				mt.Rest = append(mt.Rest, f)
			}
		case strings.HasPrefix(f, "--bwlimit="):
			if n, err := strconv.ParseInt(strings.TrimPrefix(f, "--bwlimit="), 10, 64); err == nil && n > 0 {
				mt.BwlimitKiB = n
			} else {
				mt.Rest = append(mt.Rest, f)
			}
		case strings.HasPrefix(f, "--exclude="):
			mt.Excludes = append(mt.Excludes, strings.TrimPrefix(f, "--exclude="))
		case f == "--delete" || f == "--delete-during":
			mt.Delete = config.DeleteDuring
		case f == "--delete-after":
			mt.Delete = config.DeleteAfter
		case f == "--delete-delay":
			mt.Delete = config.DeleteDelay
		default:
			mt.Rest = append(mt.Rest, f)
		}
	}
	for _, p := range config.Profiles() {
		if p.Script {
			continue
		}
		want := append(append([]string{}, p.Flags...), p.Tail...)
		if slices.Equal(want, mt.Rest) && p.Allows(mt.Delete) {
			mt.Profile = p.Name
			return mt
		}
	}
	return mt
}
