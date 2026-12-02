package legacy

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"
)

// TestCrontabArgvMatchesOldPython checks the Go port of parse_crontab +
// build_argv against the argv the old Python code produced for the 22 old
// tasks (internal/config/testdata/legacy_argv.json, gen_legacy_argv.py).
func TestCrontabArgvMatchesOldPython(t *testing.T) {
	entries, err := ReadCrontab("../config/testdata/legacy_crontab.txt")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../config/testdata/legacy_argv.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]struct {
		Argv       []string `json:"argv"`
		LegacyLock *string  `json:"legacy_lock"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 22 {
		t.Fatalf("parsed %d entries, want 22", len(entries))
	}
	for name, g := range golden {
		i := slices.IndexFunc(entries, func(e CronEntry) bool { return slices.Equal(e.Argv(), g.Argv) })
		if i < 0 {
			t.Errorf("%s: no crontab entry builds %q", name, g.Argv)
			continue
		}
		e := entries[i]
		// The golden lock falls back to the old MATRIX; the crontab only has flock'ed ones.
		if e.LegacyLock != "" && (g.LegacyLock == nil || *g.LegacyLock != e.LegacyLock) {
			t.Errorf("%s: lock %q, golden %v", name, e.LegacyLock, g.LegacyLock)
		}
		if e.Commented {
			t.Errorf("%s: parsed as commented", name)
		}
	}
	deb := entries[slices.IndexFunc(entries, func(e CronEntry) bool { return e.Destination == "/mnt2/debian" })]
	if deb.Trace != "/mnt2/debian/project/trace/mirror.hostbaran.com" || deb.Schedule != "0 */12 * * *" {
		t.Errorf("debian entry = %+v", deb)
	}
}

func TestParseCrontab(t *testing.T) {
	text := `SHELL=/bin/sh
MAILTO=root
# plain comment with many words that is not a job at all
# 0 1 * * * /usr/bin/rsync -a rsync://h/x /mnt/x/
15 4 * * * /usr/local/bin/backup
5  */2 * * * /usr/bin/flock -n /run/a.lock -c '/usr/bin/rsync -rlpt --exclude="a b" --exclude=c\ d h::m /mnt/a/'
@daily /root/job.sh
0 0 * * * rsync -a --bwlimit=100 /src/ /mnt/b && date -u > /mnt/b/trace
`
	got := ParseCrontab(text)
	if len(got) != 4 {
		t.Fatalf("got %d entries: %+v", len(got), got)
	}
	c := got[0]
	if !c.Commented || c.Line != 4 || c.Destination != "/mnt/x" || c.Schedule != "0 1 * * *" {
		t.Errorf("commented = %+v", c)
	}
	a := got[1]
	if a.Commented || a.LegacyLock != "/run/a.lock" || a.Source != "h::m" || a.Destination != "/mnt/a" ||
		!slices.Equal(a.Excludes, []string{"a b", "c d"}) || !slices.Equal(a.Flags, []string{"-rlpt"}) || a.Schedule != "5 */2 * * *" {
		t.Errorf("flock entry = %+v", a)
	}
	if want := []string{OldRsync, "--exclude=a b", "--exclude=c d", "-rlpt", "--stats", "h::m", "/mnt/a"}; !slices.Equal(a.Argv(), want) {
		t.Errorf("argv %q, want %q", a.Argv(), want)
	}
	s := got[2]
	if s.Adapter != "shell-script" || s.Script != "/root/job.sh" || s.Schedule != "@daily" || s.Key() != "script:/root/job.sh" {
		t.Errorf("script = %+v", s)
	}
	b := got[3]
	if b.Trace != "/mnt/b/trace" || b.Destination != "/mnt/b" || !slices.Equal(b.Flags, []string{"-a", "--bwlimit=100"}) {
		t.Errorf("trace entry = %+v", b)
	}
	if _, ok := ParseCommand("/usr/bin/flock -n /x -c 'echo hi'"); ok {
		t.Error("non-sync command accepted")
	}
}

func TestShellSplit(t *testing.T) {
	for in, want := range map[string][]string{
		`a "b c" 'd e' f\ g`:   {"a", "b c", "d e", "f g"},
		`--x='.~tmp~' "q\"q"`:  {"--x=.~tmp~", `q"q`},
		`  spaced   out  `:     {"spaced", "out"},
		`"a"'b'c`:              {"abc"},
		`"back\slash" '\keep'`: {`back\slash`, `\keep`},
	} {
		got, err := shellSplit(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("shellSplit(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{`"open`, `'open`} {
		if _, err := shellSplit(bad); err == nil {
			t.Errorf("shellSplit(%q) accepted", bad)
		}
	}
}

func TestReadTasksAndJobs(t *testing.T) {
	p, db := newOldDB(t, oldSchema(t)+";\n"+`CREATE TABLE jobs (id INTEGER PRIMARY KEY, task_id INTEGER, mirror_id INTEGER,
		trigger TEXT, state TEXT, outcome TEXT, queued_at TEXT, started_at TEXT, ended_at TEXT, created_at TEXT,
		dry_run INTEGER NOT NULL DEFAULT 0)`)
	addStorage(t, db)
	m1 := mustExec(t, db, `INSERT INTO mirrors(name, display_name, distribution, repo_type, status, created_at, updated_at)
		VALUES('Debian', 'Debian', 'Debian', 'apt', 'active', ?, ?)`, now, now)
	m2 := mustExec(t, db, `INSERT INTO mirrors(name, display_name, distribution, repo_type, status, created_at, updated_at)
		VALUES('ubuntu', 'Ubuntu', 'Ubuntu', 'apt', 'paused', ?, ?)`, now, now)
	t1 := mustExec(t, db, `INSERT INTO sync_tasks(mirror_id, name, adapter_type, enabled, source, destination, flags_json,
		excludes_json, lock_resource, legacy_lock_path, trace_file_rel, bwlimit_kbps, created_at, updated_at)
		VALUES(?, 'main', 'rsync', 1, 'h::debian', '/mnt2/debian', '["-avH","--delete-after"]', '["x"]', 'path:/mnt2/debian',
		'/run/d.lock', 'project/trace/t', 500, ?, ?)`, m1, now, now)
	t2 := mustExec(t, db, `INSERT INTO sync_tasks(mirror_id, name, adapter_type, enabled, source, destination, script_path,
		lock_resource, created_at, updated_at) VALUES(?, 'archive', 'shell-script', 1, 'rsync://u/ubuntu', '/mnt/ubuntu',
		'/root/archive.sh', 'x', ?, ?)`, m2, now, now)
	mustExec(t, db, `INSERT INTO sync_tasks(mirror_id, name, adapter_type, enabled, source, destination, lock_resource,
		created_at, updated_at) VALUES(?, 'second', 'rsync', 0, 'h::d2', '/mnt2/debian2', 'x', ?, ?)`, m1, now, now)
	mustExec(t, db, `INSERT INTO schedules(task_id, kind, cron_expr, enabled, created_at, updated_at) VALUES(?, 'cron', '7 */12 * * *', 1, ?, ?)`, t1, now, now)
	mustExec(t, db, `INSERT INTO schedules(task_id, kind, cron_expr, enabled, paused, created_at, updated_at) VALUES(?, 'cron', '10 */6 * * *', 1, 1, ?, ?)`, t2, now, now)
	for _, j := range []struct {
		task          int64
		trig, started string
		dry           int
	}{
		{t1, "schedule", "2026-11-01 00:07:03", 0},
		{t1, "manual", "2026-11-01 03:00:00", 0},
		{t2, "schedule", "2026-11-02T06:10:00+00:00", 1},
		{t1, "schedule", "2026-10-01 00:00:00", 0}, // outside the window
	} {
		mustExec(t, db, `INSERT INTO jobs(task_id, mirror_id, trigger, state, started_at, created_at, dry_run) VALUES(?,?,?,?,?,?,?)`,
			j.task, m1, j.trig, "completed", j.started, now, j.dry)
	}

	tasks, err := ReadTasks(p)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Import(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 {
		t.Fatalf("tasks = %+v", tasks)
	}
	for _, m := range res.Mirrors.Mirrors {
		if !slices.ContainsFunc(tasks, func(tk Task) bool { return tk.ID == m.ID }) {
			t.Errorf("imported id %q not among ReadTasks ids", m.ID)
		}
	}
	d := tasks[0]
	if d.ID != "debian" || !d.Enabled || d.Paused || d.Schedule != "7 */12 * * *" || d.Key() != "path:/mnt2/debian" {
		t.Errorf("debian task = %+v", d)
	}
	if want := []string{OldRsync, "--exclude=x", "-avH", "--delete-after", "--stats", "--bwlimit=500", "h::debian", "/mnt2/debian"}; !slices.Equal(d.Argv(), want) {
		t.Errorf("argv %q, want %q", d.Argv(), want)
	}
	if tasks[1].ID != "debian-second" || tasks[1].Enabled {
		t.Errorf("second task = %+v", tasks[1])
	}
	u := tasks[2]
	if u.ID != "ubuntu" || !u.Paused || !slices.Equal(u.Argv(), []string{"/bin/sh", "/root/archive.sh"}) || u.Key() != "script:/root/archive.sh" {
		t.Errorf("ubuntu task = %+v", u)
	}

	jobs, err := ReadJobs(p, time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 3 || !jobs[0].StartedAt.Equal(time.Date(2026, 11, 1, 0, 7, 3, 0, time.UTC)) || !jobs[2].DryRun ||
		!jobs[2].StartedAt.Equal(time.Date(2026, 11, 2, 6, 10, 0, 0, time.UTC)) {
		t.Errorf("jobs = %+v", jobs)
	}
}
