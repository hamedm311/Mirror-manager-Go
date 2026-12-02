package legacy

import (
	"fmt"
	"path"
	"strings"
	"time"
)

// OldRsync is the rsync binary the old system ran (adapters/rsync.py RSYNC).
const OldRsync = "/usr/bin/rsync"

// Task is one old sync task as the old manager stored it, for the migration
// tooling (`mirrord migrate`). Unlike Import it converts nothing: the values
// are the old ones.
type Task struct {
	TaskID      int64
	MirrorDBID  int64
	ID          string // the mirrord id import-legacy gives this task
	MirrorName  string
	TaskName    string
	Adapter     string // rsync | shell-script | …
	Source      string
	Destination string // as stored (import-crontab strips the trailing "/")
	Flags       []string
	Excludes    []string
	BwlimitKiB  int64
	Script      string
	LegacyLock  string
	Trace       string
	// Enabled: mirror not disabled, task enabled and schedule enabled.
	Enabled  bool
	Paused   bool // mirror status paused or schedule paused
	Schedule string
	Kind     string // schedule kind (cron, daily, …); "" when there is no schedule
	TZ       string
}

// Argv is the command the old manager ran for the task
// (adapters/rsync.py build_argv, or ShellScriptAdapter's /bin/sh <script>).
func (t Task) Argv() []string {
	if t.Adapter == "shell-script" {
		return []string{"/bin/sh", t.Script}
	}
	return BuildOldArgv(t.Excludes, t.Flags, t.BwlimitKiB, t.Source, t.Destination)
}

// BuildOldArgv reproduces the old adapters/rsync.py build_argv:
// rsync [--exclude=X]… <flags> --stats [--bwlimit=N] <source> <destination>.
func BuildOldArgv(excludes, flags []string, bwlimitKiB int64, source, dest string) []string {
	argv := []string{OldRsync}
	for _, x := range excludes {
		argv = append(argv, "--exclude="+x)
	}
	argv = append(argv, flags...)
	hasStats := false
	for _, a := range argv {
		if a == "--stats" {
			hasStats = true
		}
	}
	if !hasStats {
		argv = append(argv, "--stats")
	}
	if bwlimitKiB > 0 {
		argv = append(argv, fmt.Sprintf("--bwlimit=%d", bwlimitKiB))
	}
	return append(argv, source, dest)
}

// ReadTasks reads every sync task of the old database (opened read-only)
// with its mirror and schedule, in the order import-legacy converts them
// and with the same ids.
func ReadTasks(dbPath string) ([]Task, error) {
	db, err := openRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	im := &importer{db: db, res: &Result{}}
	mrows, ok, err := im.selectRows("mirrors", mirrorCols, "id")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("legacy db has no mirrors table (is this the old mirror-manager DB?)")
	}
	trows, ok, err := im.selectRows("sync_tasks", taskCols, "id")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("legacy db has no sync_tasks table")
	}
	srows, _, err := im.selectRows("schedules", schedCols, "id")
	if err != nil {
		return nil, err
	}
	sched := map[int64]row{}
	for _, s := range srows {
		sched[s.i64("task_id")] = s
	}
	tasksOf := map[int64][]row{}
	for _, t := range trows {
		tasksOf[t.i64("mirror_id")] = append(tasksOf[t.i64("mirror_id")], t)
	}
	var out []Task
	usedIDs := map[string]bool{}
	for _, mr := range mrows {
		name := mr.str("name")
		for ti, t := range tasksOf[mr.i64("id")] {
			// Same id assignment as importer.mirrors.
			base := name
			if ti > 0 {
				base = name + "-" + t.str("name")
			}
			id := sanitizeID(base)
			for b, n := id, 2; usedIDs[id]; n++ {
				id = fmt.Sprintf("%s-%d", b, n)
			}
			usedIDs[id] = true

			flags, _ := decodeJSONList(t.str("flags_json"))
			excl, _ := decodeJSONList(t.str("excludes_json"))
			status := mr.str("status")
			tk := Task{
				TaskID: t.i64("id"), MirrorDBID: mr.i64("id"), ID: id, MirrorName: name,
				TaskName: t.str("name"), Adapter: t.str("adapter_type"), Source: t.str("source"),
				Destination: t.str("destination"), Flags: flags, Excludes: excl,
				BwlimitKiB: t.i64("bwlimit_kbps"), Script: t.str("script_path"),
				LegacyLock: t.str("legacy_lock_path"), Trace: t.str("trace_file_rel"),
				Enabled: status != "disabled" && t.i64("enabled") == 1,
				Paused:  status == "paused",
			}
			if s, ok := sched[t.i64("id")]; ok {
				tk.Schedule = strings.TrimSpace(s.str("cron_expr"))
				tk.Kind, tk.TZ = s.str("kind"), s.str("tz")
				tk.Enabled = tk.Enabled && s.i64("enabled") == 1
				tk.Paused = tk.Paused || s.i64("paused") == 1
			} else {
				tk.Enabled = false
			}
			out = append(out, tk)
		}
	}
	return out, nil
}

// MatchKey is the identity the migration tooling uses to pair an old task
// or cron line with a mirrord mirror: the script path for scripts, else the
// cleaned destination directory.
func MatchKey(adapter, script, dest string) string {
	if adapter == "shell-script" {
		return "script:" + script
	}
	if dest == "" {
		return ""
	}
	return "path:" + path.Clean(strings.TrimRight(dest, "/"))
}

// Key is the task's MatchKey.
func (t Task) Key() string { return MatchKey(t.Adapter, t.Script, t.Destination) }

// Job is one run of the old manager's queue (jobs table).
type Job struct {
	ID        int64
	TaskID    int64
	Trigger   string // schedule|manual|api|migration|retry
	State     string
	Outcome   string
	QueuedAt  time.Time
	StartedAt time.Time // zero = never started
	EndedAt   time.Time
	DryRun    bool
}

// oldTimeLayouts are the timestamp formats of the old DB (db.utcnow, and
// ISO forms written by some code paths). All are UTC.
var oldTimeLayouts = []string{"2006-01-02 15:04:05", time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05.999999"}

func parseOldTime(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, l := range oldTimeLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// ReadJobs returns the old manager's jobs whose start (or, if never
// started, queue) time lies in [from, to), oldest first. A database without
// a jobs table yields no jobs.
func ReadJobs(dbPath string, from, to time.Time) ([]Job, error) {
	db, err := openRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	im := &importer{db: db, res: &Result{}}
	rows, ok, err := im.selectRows("jobs", []string{"id", "task_id", "trigger", "state", "outcome",
		"queued_at", "started_at", "ended_at", "dry_run"}, "id")
	if err != nil || !ok {
		return nil, err
	}
	var out []Job
	for _, r := range rows {
		j := Job{ID: r.i64("id"), TaskID: r.i64("task_id"), Trigger: r.str("trigger"), State: r.str("state"),
			Outcome: r.str("outcome"), QueuedAt: parseOldTime(r.str("queued_at")),
			StartedAt: parseOldTime(r.str("started_at")), EndedAt: parseOldTime(r.str("ended_at")),
			DryRun: r.i64("dry_run") == 1}
		at := j.StartedAt
		if at.IsZero() {
			at = j.QueuedAt
		}
		if at.IsZero() || at.Before(from) || !at.Before(to) {
			continue
		}
		out = append(out, j)
	}
	return out, nil
}
