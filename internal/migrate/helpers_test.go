package migrate

import (
	"database/sql"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"
)

var update = flag.Bool("update", false, "rewrite golden files")

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// oldDB is an old-schema database (configuration tables + jobs) for tests.
type oldDB struct {
	t    *testing.T
	path string
	db   *sql.DB
}

const oldNow = "2026-11-01 00:00:00"

func newOldDB(t *testing.T) *oldDB {
	t.Helper()
	ddl, err := os.ReadFile("testdata/old_schema.sql")
	must(t, err)
	p := filepath.Join(t.TempDir(), "mirrormgr.db")
	db, err := sql.Open("sqlite3", "file:"+p)
	must(t, err)
	t.Cleanup(func() { db.Close() })
	for _, stmt := range strings.Split(string(ddl), ";\n") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("ddl %q: %v", stmt, err)
		}
	}
	return &oldDB{t: t, path: p, db: db}
}

func (o *oldDB) exec(q string, args ...any) int64 {
	o.t.Helper()
	res, err := o.db.Exec(q, args...)
	if err != nil {
		o.t.Fatalf("%s: %v", q, err)
	}
	id, _ := res.LastInsertId()
	return id
}

type oldTask struct {
	name, adapter, source, dest, script, lock, sched, flags, status string
	enabled, paused                                                 bool
}

// add inserts a mirror with one task and schedule; it returns the task id.
func (o *oldDB) add(s oldTask) int64 {
	o.t.Helper()
	if s.status == "" {
		s.status = "active"
	}
	if s.adapter == "" {
		s.adapter = "rsync"
	}
	if s.flags == "" {
		s.flags = "[]"
	}
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	m := o.exec(`INSERT INTO mirrors(name, display_name, distribution, repo_type, status, created_at, updated_at)
		VALUES(?, ?, 'x', 'apt', ?, ?, ?)`, s.name, s.name, s.status, oldNow, oldNow)
	tid := o.exec(`INSERT INTO sync_tasks(mirror_id, name, adapter_type, enabled, source, destination, flags_json,
		script_path, lock_resource, legacy_lock_path, created_at, updated_at) VALUES(?, 'main', ?, ?, ?, ?, ?, ?, 'x', ?, ?, ?)`,
		m, s.adapter, b(s.enabled), s.source, s.dest, s.flags, nullIfEmpty(s.script), nullIfEmpty(s.lock), oldNow, oldNow)
	if s.sched != "" {
		o.exec(`INSERT INTO schedules(task_id, kind, cron_expr, enabled, paused, created_at, updated_at) VALUES(?, 'cron', ?, ?, ?, ?, ?)`,
			tid, s.sched, b(s.enabled), b(s.paused), oldNow, oldNow)
	}
	return tid
}

func (o *oldDB) job(task int64, trigger, started string, dry bool) {
	o.t.Helper()
	d := 0
	if dry {
		d = 1
	}
	o.exec(`INSERT INTO jobs(task_id, mirror_id, trigger, state, started_at, created_at, dry_run)
		VALUES(?, (SELECT mirror_id FROM sync_tasks WHERE id=?), ?, 'completed', ?, ?, ?)`, task, task, trigger, started, oldNow, d)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func golden(t *testing.T, path, got string) {
	t.Helper()
	if *update {
		must(t, os.WriteFile(path, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(path)
	must(t, err)
	if string(want) != got {
		t.Errorf("output differs from %s (run go test -update):\n--- got ---\n%s", path, got)
	}
}
