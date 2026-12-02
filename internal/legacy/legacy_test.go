package legacy

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// newOldDB creates an old-schema database in a temp dir and returns its path
// and a writable handle for seeding.
func newOldDB(t *testing.T, ddl string) (string, *sql.DB) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mirrormgr.db")
	db, err := sql.Open("sqlite3", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, stmt := range strings.Split(ddl, ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("ddl %q: %v", stmt, err)
		}
	}
	return p, db
}

func oldSchema(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/old_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) int64 {
	t.Helper()
	res, err := db.Exec(q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	id, _ := res.LastInsertId()
	return id
}

const now = "2026-11-01T00:00:00+00:00"

func addStorage(t *testing.T, db *sql.DB) {
	mustExec(t, db, `INSERT INTO storage_locations(path, fs_uuid) VALUES('/mnt','8c2d33f4-7e0a-4b8e-9d7c-2a1f3b4c5d6e')`)
	mustExec(t, db, `INSERT INTO storage_locations(path, fs_uuid) VALUES('/mnt2','1f0e2d3c-4b5a-6978-8a9b-0c1d2e3f4a5b')`)
	mustExec(t, db, `INSERT INTO storage_locations(path, fs_uuid) VALUES('/mnt3', NULL)`)
}

type taskSpec struct {
	name, display, repo, adapter, source, dest, script, lock, trace, sched, tz, extra, status string
	flags, excludes                                                                           []string
	timeout, priority, bwlimit                                                                int
	enabled                                                                                   bool
}

func addTask(t *testing.T, db *sql.DB, s taskSpec) {
	t.Helper()
	if s.display == "" {
		s.display = s.name
	}
	if s.status == "" {
		s.status = "active"
	}
	if s.adapter == "" {
		s.adapter = "rsync"
	}
	if s.timeout == 0 {
		s.timeout = 28800
	}
	if s.priority == 0 {
		s.priority = 9
	}
	if s.tz == "" {
		s.tz = "UTC"
	}
	if s.extra == "" {
		s.extra = "{}"
	}
	fl, _ := json.Marshal(append([]string{}, s.flags...))
	ex, _ := json.Marshal(append([]string{}, s.excludes...))
	mid := mustExec(t, db, `INSERT INTO mirrors(name, display_name, distribution, repo_type, status, webroot_symlink, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?)`, s.name, s.display, s.display, s.repo, s.status, "/mnt/mirror.hostbaran.com/"+s.name, now, now)
	en := 0
	if s.enabled {
		en = 1
	}
	var bw any
	if s.bwlimit > 0 {
		bw = s.bwlimit
	}
	tid := mustExec(t, db, `INSERT INTO sync_tasks(mirror_id, name, adapter_type, enabled, source, destination, flags_json,
		excludes_json, script_path, extra_args_json, lock_resource, legacy_lock_path, trace_file_rel, timeout_sec, priority, bwlimit_kbps,
		created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid, s.name, s.adapter, en, s.source, s.dest, string(fl), string(ex), nullIf(s.script), s.extra,
		"path:"+s.dest, nullIf(s.lock), nullIf(s.trace), s.timeout, s.priority, bw, now, now)
	if s.sched != "" {
		mustExec(t, db, `INSERT INTO schedules(task_id, kind, cron_expr, tz, enabled, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
			tid, "cron", s.sched, s.tz, en, now, now)
	}
}

func nullIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// TestImportOld22 seeds the old DB with the 22 old tasks exactly as the old
// import stored them (flags from the golden old argv, schedules/locks/trace
// from the example config) and checks the importer reproduces the argv of
// deploy/examples for every task.
func TestImportOld22(t *testing.T) {
	raw, err := os.ReadFile("../config/testdata/legacy_argv.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]struct {
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	ex, err := config.Load("../../deploy/examples")
	if err != nil {
		t.Fatal(err)
	}
	repoOf := map[string]string{"apt": "apt", "yum": "yum", "pacman": "pacman", "bsd": "bsd", "gentoo": "gentoo", "iso": "iso", "generic": "other"}
	p, db := newOldDB(t, oldSchema(t))
	addStorage(t, db)
	for _, m := range ex.Mirrors {
		old := golden[m.ID].Argv
		s := taskSpec{name: m.ID, display: m.Name, repo: repoOf[m.Health.Kind], dest: m.Path, lock: m.LegacyLock,
			sched: m.Schedule, timeout: int(m.Timeout.Seconds()), priority: m.Priority, enabled: true}
		if m.Trace != nil {
			s.trace = m.Trace.File
		}
		if m.Profile == "script" {
			s.adapter, s.script, s.source = "shell-script", old[1], m.Upstreams[0]
			if m.ID == "ubuntu" {
				s.extra = `{"stale_marker_name": "Archive-Update-in-Progress-ubuntu.hostbaran.com"}`
			}
		} else {
			s.source = old[len(old)-2]
			for _, a := range old[1 : len(old)-2] {
				switch {
				case strings.HasPrefix(a, "--exclude="):
					s.excludes = append(s.excludes, strings.TrimPrefix(a, "--exclude="))
				case a != "--stats":
					s.flags = append(s.flags, a)
				}
			}
		}
		addTask(t, db, s)
	}
	db.Close()

	res, err := Import(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Mirrors.Mirrors) != 22 {
		t.Fatalf("imported %d mirrors", len(res.Mirrors.Mirrors))
	}
	cfg := &config.Config{Global: config.Global{Volumes: res.Volumes}, Mirrors: res.Mirrors.Mirrors}
	config.ApplyDefaults(cfg)
	for _, m := range cfg.Mirrors {
		want, _ := ex.MirrorByID(m.ID)
		if m.Profile != want.Profile || m.Path != want.Path || m.Volume != want.Volume || m.Schedule != want.Schedule ||
			m.LegacyLock != want.LegacyLock || m.Timeout != want.Timeout || m.Priority != want.Priority || !m.Enabled {
			t.Errorf("%s: imported %+v\nexample %+v", m.ID, m, want)
			continue
		}
		up := ""
		if len(m.Upstreams) > 0 {
			up = m.Upstreams[0]
		}
		got, err := m.Argv(cfg.Global, up)
		if err != nil {
			t.Errorf("%s: %v", m.ID, err)
			continue
		}
		wantArgv, _ := want.Argv(ex.Global, want.Upstreams[0])
		if !slices.Equal(got, wantArgv) {
			t.Errorf("%s argv\n got %q\nwant %q", m.ID, got, wantArgv)
		}
	}
	// Generic health kinds need a sentinel: the importer must say so.
	assertWarning(t, res.Warnings, "mirror plesk-linux: health kind generic needs a sentinel")
	assertWarning(t, res.Warnings, "mirror ubuntu: stale marker cleanup")
	assertWarning(t, res.Warnings, "mirror ubuntu: script /root/archive.sh was run as `/bin/sh /root/archive.sh`")
	assertWarning(t, res.Warnings, "mirror mariadb: source \"mirror.netcologne.de::mariadb\" written as \"rsync://mirror.netcologne.de/mariadb\"")
	assertWarning(t, res.Warnings, "mirror almalinux: old flags had no --timeout")
	assertWarning(t, res.Warnings, "mirror debian: trace project/trace/mirror.hostbaran.com is now excluded")
	assertWarning(t, res.Warnings, "volume mnt3: no fs_uuid recorded")
	if len(res.Volumes) != 3 || res.Volumes[1].ID != "mnt2" || res.Volumes[1].UUID == "" || res.Volumes[1].MinFree != 50<<30 {
		t.Errorf("volumes = %+v", res.Volumes)
	}
	if err := cfg.Validate(); err != nil {
		// Only the generic-sentinel problems are expected.
		for _, line := range strings.Split(err.Error(), "\n") {
			if !strings.Contains(line, "health.sentinel") {
				t.Errorf("unexpected validation error: %s", line)
			}
		}
	}
}

func assertWarning(t *testing.T, ws []string, sub string) {
	t.Helper()
	for _, w := range ws {
		if strings.Contains(w, sub) {
			return
		}
	}
	t.Errorf("no warning containing %q in:\n%s", sub, strings.Join(ws, "\n"))
}

func TestImportEdgeCases(t *testing.T) {
	p, db := newOldDB(t, oldSchema(t))
	addStorage(t, db)
	debFlags := []string{"-avH", "--numeric-ids", "--partial", "--delete-after", "--delay-updates", "--timeout=600"}
	addTask(t, db, taskSpec{name: "weird", repo: "apt", source: "rsync://a.example.com/x/", dest: "/mnt2/weird",
		flags: []string{"-rlpt", "--checksum", "--delete"}, sched: "0 1 * * *", enabled: true})
	addTask(t, db, taskSpec{name: "tehran", repo: "apt", source: "rsync://a.example.com/t/", dest: "/mnt2/tehran",
		flags: debFlags, sched: "0 1 * * *", tz: "Asia/Tehran", enabled: true})
	addTask(t, db, taskSpec{name: "paused", repo: "yum", status: "paused", source: "a.example.com::p", dest: "/mnt3/paused",
		flags: debFlags, sched: "0 2 * * *", enabled: true, bwlimit: 2048})
	addTask(t, db, taskSpec{name: "disabled", repo: "iso", status: "disabled", source: "rsync://a.example.com/d/", dest: "/mnt3/disabled",
		flags: debFlags, sched: "0 3 * * *", enabled: true})
	addTask(t, db, taskSpec{name: "manual", repo: "other", adapter: "manual", source: "", dest: "/mnt3/manual", sched: "0 4 * * *"})
	addTask(t, db, taskSpec{name: "nosched", repo: "apt", source: "rsync://a.example.com/n/", dest: "/mnt3/nosched", flags: debFlags, enabled: true})
	addTask(t, db, taskSpec{name: "outside", repo: "apt", source: "rsync://a.example.com/o/", dest: "/srv/outside", flags: debFlags, sched: "0 5 * * *"})
	addTask(t, db, taskSpec{name: "Bad_Name", repo: "pacman", source: "rsync://a.example.com/b/", dest: "/mnt3/bad", flags: debFlags,
		excludes: []string{"ok*", "bad name"}, sched: "0 6 * * *", enabled: true})
	addTask(t, db, taskSpec{name: "local", repo: "apt", source: "/tmp/src", dest: "/mnt3/local", flags: debFlags, sched: "0 7 * * *", enabled: true})
	mustExec(t, db, `INSERT INTO mirrors(name, display_name, distribution, repo_type, description, created_at, updated_at)
		VALUES('tracking','Tracking','X','other','site text',?,?)`, now, now)
	mustExec(t, db, `UPDATE sync_tasks SET concurrency_group='heavy', health_after_sync=1 WHERE name='weird'`)
	mustExec(t, db, `UPDATE schedules SET retry_backoff_json='["5m"]', stagger_sec=60, misfire_policy='skip', max_attempts=4, paused=1
		WHERE task_id=(SELECT id FROM sync_tasks WHERE name='weird')`)
	mustExec(t, db, `UPDATE storage_locations SET warn_pct=85.5, max_concurrent=2, warn_free_bytes=1 WHERE path='/mnt'`)
	mustExec(t, db, `INSERT INTO public_endpoints(mirror_id, domain, public_url, doc_root, served_by) VALUES((SELECT id FROM mirrors WHERE name='weird'),'d','u','/','rsyncd')`)

	mustExec(t, db, `INSERT INTO ondemand_mirrors(name, domain, filename, origin_base, origin_host, storage_root, allow_insecure_origin,
		created_at, updated_at, ttl_sec, stale_grace_sec, aliases_json, ssl_mode, ssl_cert_path, ssl_key_path, redirect_hosts,
		fetch_connections, parallel_min_mb, max_cache_mb)
		VALUES('repo.imunify360.cloudlinux.com','repo.imunify360.cloudlinux.com','repo.imunify360.cloudlinux.com.conf',
		'https://repo.imunify360.cloudlinux.com/','repo.imunify360.cloudlinux.com','/mnt/repo.imunify360.cloudlinux.com',1,?,?,
		3600, 0, '["imunify.mirror.example.com", "IMUNIFY.mirror.example.com."]','manual','/etc/ssl/c.pem','/etc/ssl/c.key',
		'bunny.cl-mirror.net, cdn.example.net  bunny.cl-mirror.net', 12, 0, 20480)`, now, now)
	mustExec(t, db, `INSERT INTO ondemand_mirrors(name, domain, filename, origin_base, origin_host, storage_root, created_at, updated_at, ssl_mode)
		VALUES('jet','repo.jetlicense.example.com','jet.conf','https://repo.jetlicense.com','other.example.com','/mnt/jet',?,?,'off')`, now, now)
	db.Close()

	res, err := Import(p)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]config.Mirror{}
	for _, m := range res.Mirrors.Mirrors {
		byID[m.ID] = m
	}
	// run_once (the old default) is not what mirrord does after an outage
	// longer than misfire_window: one summary warning says so.
	if !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.Contains(w, "misfire_policy run_once") && strings.Contains(w, "limits.misfire_window")
	}) {
		t.Errorf("no run_once warning in %q", res.Warnings)
	}
	tests := []struct {
		id      string
		enabled bool
		warn    string
	}{
		{"weird", false, "rsync flags [\"-rlpt\" \"--checksum\" \"--delete\"] match no profile"},
		{"weird", false, "concurrency_group \"heavy\""},
		{"weird", false, "health_after_sync"},
		{"weird", false, "retry_backoff [\"5m\"]"},
		{"weird", false, "stagger_sec=60 ignored"},
		{"weird", false, "misfire_policy \"skip\""},
		{"weird", false, "max_attempts=4"},
		{"weird", false, "schedule was paused"},
		{"tehran", false, "schedule timezone was Asia/Tehran"},
		{"paused", true, "was paused in the old system"},
		{"paused", true, "source \"a.example.com::p\" written as \"rsync://a.example.com/p\""},
		{"disabled", false, ""},
		{"nosched", false, "has no schedule"},
		{"outside", false, "destination /srv/outside is not under any storage location"},
		{"bad-name", true, "exclude \"bad name\" is outside the allowed pattern charset"},
		{"local", true, "local source \"/tmp/src\" is not supported"},
	}
	for _, tt := range tests {
		m, ok := byID[tt.id]
		if !ok {
			t.Errorf("mirror %s not imported", tt.id)
			continue
		}
		if tt.warn != "" {
			assertWarning(t, res.Warnings, "mirror "+tt.id+": "+tt.warn)
		}
		_ = m
	}
	if byID["weird"].Profile != "rsync-archive" || byID["weird"].Enabled {
		t.Errorf("unmatched flags must give a disabled rsync-archive mirror: %+v", byID["weird"])
	}
	if !byID["weird"].Publish.RsyncModule || !byID["weird"].Publish.HTTPS {
		t.Errorf("publish = %+v", byID["weird"].Publish)
	}
	if byID["tehran"].Enabled || byID["disabled"].Enabled || byID["nosched"].Enabled {
		t.Error("tehran/disabled/nosched must be disabled")
	}
	if m := byID["paused"]; m.Bwlimit != 2048*1024 || m.Upstreams[0] != "rsync://a.example.com/p" || m.Profile != "legacy-debian" || m.Category != "rhel" {
		t.Errorf("paused = %+v", m)
	}
	if !slices.Equal(byID["bad-name"].Excludes, []string{"ok*"}) {
		t.Errorf("excludes = %q", byID["bad-name"].Excludes)
	}
	if byID["local"].Enabled {
		t.Error("local-source mirror must be disabled")
	}
	if _, ok := byID["manual"]; ok {
		t.Error("manual adapter must not be imported")
	}
	assertWarning(t, res.Warnings, `mirror "Bad_Name" task "Bad_Name": id becomes "bad-name"`)
	assertWarning(t, res.Warnings, "mirror manual: adapter \"manual\" has no mirrord equivalent")
	assertWarning(t, res.Warnings, "mirror \"tracking\" has no sync task")
	assertWarning(t, res.Warnings, "site metadata")
	assertWarning(t, res.Warnings, "volume mnt: warn_pct 85.5 rounded to 86")
	assertWarning(t, res.Warnings, "volume mnt: max_concurrent=2")
	assertWarning(t, res.Warnings, "volume mnt: absolute free-space alert thresholds")

	if len(res.OnDemand.Mirrors) != 2 {
		t.Fatalf("ondemand = %+v", res.OnDemand.Mirrors)
	}
	o := res.OnDemand.Mirrors[0]
	if o.ID != "repo-imunify360-cloudlinux-com" || o.Origin != "https://repo.imunify360.cloudlinux.com" ||
		o.TTL.Duration != time.Hour || o.StaleGrace.Duration != 0 || o.ParallelMinMB != 0 || o.FetchConnections != 12 ||
		o.MaxCacheMB != 20480 || !o.AllowPrivateOrigin || !o.InsecureTLS || o.TLS.Mode != "manual" || o.TLS.Cert != "/etc/ssl/c.pem" ||
		!slices.Equal(o.Aliases, []string{"imunify.mirror.example.com"}) ||
		!slices.Equal(o.RedirectHosts, []string{"bunny.cl-mirror.net", "cdn.example.net"}) || !o.Enabled {
		t.Errorf("ondemand[0] = %+v", o)
	}
	assertWarning(t, res.Warnings, "instant mirror repo-imunify360-cloudlinux-com: old name \"repo.imunify360.cloudlinux.com\" becomes id")
	assertWarning(t, res.Warnings, "instant mirror repo-imunify360-cloudlinux-com: allow_insecure_origin=1")
	assertWarning(t, res.Warnings, "nginx site file \"repo.imunify360.cloudlinux.com.conf\"")
	o2 := res.OnDemand.Mirrors[1]
	if o2.ID != "jet" || o2.TLS.Mode != "none" || o2.StaleGrace.Duration != 24*time.Hour || o2.ParallelMinMB != 2 || o2.FetchConnections != 8 {
		t.Errorf("ondemand[1] = %+v", o2)
	}
	assertWarning(t, res.Warnings, "instant mirror jet: origin_host \"other.example.com\" differs")

	// The explicit zeros must survive the YAML round trip through Load.
	var buf bytes.Buffer
	if err := encodeYAML(&buf, res.OnDemand); err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse("", []byte("volumes: [{id: mnt, mount: /mnt}]\n"), []byte("mirrors: []\n"), buf.Bytes())
	if err != nil {
		t.Fatalf("round trip:\n%s\n%v", buf.String(), err)
	}
	if c.OnDemand[0].StaleGrace.Duration != 0 || c.OnDemand[0].ParallelMinMB != 0 {
		t.Errorf("explicit zeros lost in round trip: %+v", c.OnDemand[0])
	}
}

// TestImportOldSchemaVersion imports a DB from an early old release: no
// fs_uuid, no ondemand_mirrors, no health_after_sync, schedules without the
// later columns. Missing columns read as NULL and use defaults.
func TestImportOldSchemaVersion(t *testing.T) {
	ddl := `CREATE TABLE mirrors (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, display_name TEXT NOT NULL,
  distribution TEXT NOT NULL, repo_type TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active', webroot_symlink TEXT,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE storage_locations (id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, min_free_bytes INTEGER NOT NULL DEFAULT 53687091200);
CREATE TABLE sync_tasks (id INTEGER PRIMARY KEY, mirror_id INTEGER NOT NULL, name TEXT NOT NULL, adapter_type TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 0, source TEXT NOT NULL, destination TEXT NOT NULL, flags_json TEXT NOT NULL DEFAULT '[]',
  excludes_json TEXT NOT NULL DEFAULT '[]', script_path TEXT, lock_resource TEXT NOT NULL, legacy_lock_path TEXT,
  trace_file_rel TEXT, timeout_sec INTEGER NOT NULL DEFAULT 28800, priority INTEGER NOT NULL DEFAULT 9);
CREATE TABLE schedules (id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL UNIQUE, kind TEXT NOT NULL, cron_expr TEXT,
  enabled INTEGER NOT NULL DEFAULT 0)`
	p, db := newOldDB(t, ddl)
	mustExec(t, db, `INSERT INTO storage_locations(path) VALUES('/mnt3')`)
	mustExec(t, db, `INSERT INTO mirrors(name, display_name, distribution, repo_type, created_at, updated_at) VALUES('gentoo','Gentoo','Gentoo','gentoo',?,?)`, now, now)
	mustExec(t, db, `INSERT INTO sync_tasks(mirror_id, name, adapter_type, enabled, source, destination, flags_json, lock_resource)
		VALUES(1,'gentoo','rsync',1,'ftp.fau.de::gentoo','/mnt3/gentoo/','["-avH","--numeric-ids","--partial","--delete-after","--delay-updates","--timeout=600"]','path:/mnt3/gentoo')`)
	mustExec(t, db, `INSERT INTO schedules(task_id, kind, cron_expr, enabled) VALUES(1,'daily','35 */12 * * *',1)`)
	db.Close()
	res, err := Import(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Mirrors.Mirrors) != 1 || len(res.OnDemand.Mirrors) != 0 {
		t.Fatalf("got %+v", res)
	}
	m := res.Mirrors.Mirrors[0]
	if m.Path != "/mnt3/gentoo" || m.Volume != "mnt3" || m.Profile != "legacy-debian" || !m.Enabled ||
		m.Schedule != "35 */12 * * *" || m.Health.Kind != "gentoo" || m.IOTimeout.Duration != 600*time.Second {
		t.Errorf("mirror = %+v", m)
	}
	assertWarning(t, res.Warnings, "schedule kind \"daily\" converted to its cron expression")
	if res.Volumes[0].MinFree != 50<<30 {
		t.Errorf("volume = %+v", res.Volumes[0])
	}
}

func TestImportIsReadOnly(t *testing.T) {
	p, db := newOldDB(t, oldSchema(t))
	addStorage(t, db)
	addTask(t, db, taskSpec{name: "debian", repo: "apt", source: "rsync://ftp.tr.debian.org/debian/", dest: "/mnt2/debian",
		flags: []string{"-avH", "--numeric-ids", "--partial", "--delete-after", "--delay-updates", "--timeout=600"}, sched: "7 */12 * * *"})
	db.Close()
	before, _ := os.ReadFile(p)
	st0, _ := os.Stat(p)
	if err := os.Chmod(p, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := Import(p); err != nil {
		t.Fatalf("import of a read-only file: %v", err)
	}
	after, _ := os.ReadFile(p)
	st1, _ := os.Stat(p)
	if sha256.Sum256(before) != sha256.Sum256(after) || !st0.ModTime().Equal(st1.ModTime()) {
		t.Error("import modified the old database")
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range entries {
		if e.Name() != filepath.Base(p) {
			t.Errorf("import created %s next to the DB", e.Name())
		}
	}
}

func TestImportErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := Import(filepath.Join(dir, "missing.db")); err == nil {
		t.Error("missing file: want error")
	}
	if _, err := Import(dir); err == nil {
		t.Error("directory: want error")
	}
	junk := filepath.Join(dir, "junk.db")
	os.WriteFile(junk, []byte("not a database at all, definitely not sqlite"), 0o644)
	if _, err := Import(junk); err == nil {
		t.Error("junk file: want error")
	}
	empty, db := newOldDB(t, "CREATE TABLE other(x)")
	db.Close()
	if _, err := Import(empty); err == nil || !strings.Contains(err.Error(), "no mirrors table") {
		t.Errorf("foreign DB: err = %v", err)
	}
}

func TestMatchFlags(t *testing.T) {
	tests := []struct {
		flags   []string
		profile string
		del     string
		timeout time.Duration
	}{
		{[]string{"-rlptvSH", "--delete-delay", "--delay-updates"}, "legacy-rhel", "delay", 0},
		{[]string{"-avH", "--numeric-ids", "--safe-links", "--delete-delay", "--delay-updates"}, "legacy-cloudlinux", "delay", 0},
		{[]string{"-a", "--partial", "--delete-after", "--delay-updates"}, "legacy-mariadb", "after", 0},
		{[]string{"-avH", "--numeric-ids", "--stats", "--partial", "--delete-after", "--delay-updates", "--timeout=600"}, "legacy-debian", "after", 600 * time.Second},
		{[]string{"-v", "--perms", "--recursive", "--times", "--links", "--hard-links", "--stats", "--partial", "--delete-after", "--delay-updates"}, "legacy-arch", "after", 0},
		{[]string{"-rlptH", "--safe-links", "--delete-delay", "--delay-updates", "--timeout=300"}, "rsync-archive", "delay", 300 * time.Second},
		{[]string{"-rlptH", "--safe-links", "--delete-after"}, "rsync-iso", "after", 0},
		{[]string{"-rlpt", "--delete"}, "rsync-plain", "during", 0},
		{[]string{"-avH", "--numeric-ids", "--partial", "--delay-updates"}, "", "none", 0}, // no delete: not allowed by legacy-debian
		{[]string{"-avH", "--rsh=ssh", "--delete-after", "--delay-updates"}, "", "after", 0},
		{[]string{"-rlpt", "--delete", "--timeout=x"}, "", "during", 0},
	}
	for _, tt := range tests {
		mt := MatchFlags(tt.flags)
		if mt.Profile != tt.profile || mt.Delete != tt.del || mt.IOTimeout != tt.timeout {
			t.Errorf("MatchFlags(%q) = %+v, want %s/%s/%v", tt.flags, mt, tt.profile, tt.del, tt.timeout)
		}
	}
}

func TestConvertSource(t *testing.T) {
	tests := []struct{ in, want string }{
		{"mirror.netcologne.de::mariadb", "rsync://mirror.netcologne.de/mariadb"},
		{"rsync://ftp.se.freebsd.org::FreeBSD", "rsync://ftp.se.freebsd.org/FreeBSD"},
		{"pub.linuxmint.com::pub/sub", "rsync://pub.linuxmint.com/pub/sub"},
		{"rsync://ftp.fau.de/epel", "rsync://ftp.fau.de/epel"},
		{"/local/path", "/local/path"},
	}
	for _, tt := range tests {
		if got, _ := convertSource(tt.in); got != tt.want {
			t.Errorf("convertSource(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSanitizeID(t *testing.T) {
	for in, want := range map[string]string{
		"debian": "debian", "Bad_Name": "bad-name", "repo.jetlicense.com": "repo-jetlicense-com",
		"--x--": "x", "": "unnamed", strings.Repeat("a", 70): strings.Repeat("a", 63),
	} {
		if got := sanitizeID(in); got != want {
			t.Errorf("sanitizeID(%q) = %q, want %q", in, got, want)
		}
	}
}
