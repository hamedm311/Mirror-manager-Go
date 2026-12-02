package migrate

import (
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/legacy"
)

// Documented, intentional differences between the old command and mirrord's
// (D1–D7: docs/adr/0001-rsync-profiles.md; S1: the stagger of the old
// docs/04-migration.md §2, also stored in the old DB; O1: option order).
const (
	DiffDestSlash    = "D1"
	DiffTimeout      = "D2"
	DiffDaemonURL    = "D3"
	DiffTraceExclude = "D4"
	DiffScriptExec   = "D5"
	DiffSafety       = "D6"
	DiffNoOwner      = "D7"
	DiffStagger      = "S1"
	DiffBwlimitOrder = "O1"
)

// DiffText describes each documented difference.
var DiffText = map[string]string{
	DiffDestSlash:    "destination gets a trailing / (same rsync behaviour)",
	DiffTimeout:      "--timeout=<io_timeout> always passed",
	DiffDaemonURL:    "host::module written as rsync://host/module",
	DiffSafety:       "--safe-links and --chmod=ug-s always passed (no escaping symlinks, no setuid/setgid)",
	DiffNoOwner:      "-a reduced to -rlpt (no upstream owner/group, no device files as root)",
	DiffTraceExclude: "trace file excluded from deletion (--exclude=/<trace>)",
	DiffScriptExec:   "script executed directly (shebang), not via /bin/sh",
	DiffStagger:      "schedule staggered: same fires shifted by < 60 min",
	DiffBwlimitOrder: "--bwlimit placed before --stats (option order only)",
}

// PlanInput is what Plan compares. Tasks come from the old DB (nil when
// none was given), Cron from the saved root crontab (nil when none).
type PlanInput struct {
	Config   *config.Config
	Tasks    []legacy.Task
	HaveDB   bool
	Cron     []legacy.CronEntry
	HaveCron bool
	// CronLocation is the time zone cron evaluated the crontab in (the
	// host's local zone; default UTC). mirrord schedules are UTC.
	CronLocation *time.Location
}

// PlanRow is the comparison for one mirror (or one unmatched old entry).
type PlanRow struct {
	ID     string
	Mirror *config.Mirror // nil: old entry without a mirror
	Task   *legacy.Task
	Cron   *legacy.CronEntry

	OldSchedule, OldScheduleFrom string
	ScheduleVerdict              string
	OldArgv, NewArgv             []string
	OldArgvFrom                  string
	OldLock                      string
	Diffs                        []string
	Notes                        []string
	Problems                     []string
}

// Status is UNEXPECTED, NOTE or OK.
func (r PlanRow) Status() string {
	switch {
	case len(r.Problems) > 0:
		return "UNEXPECTED"
	case len(r.Notes) > 0:
		return "NOTE"
	}
	return "OK"
}

// PlanResult is the whole comparison.
type PlanResult struct {
	Rows     []PlanRow
	Shadow   bool
	HaveDB   bool
	HaveCron bool
	CronTZ   string
}

// Unexpected counts the rows with unexpected differences.
func (p *PlanResult) Unexpected() int {
	n := 0
	for _, r := range p.Rows {
		if len(r.Problems) > 0 {
			n++
		}
	}
	return n
}

func mirrorKey(m config.Mirror) string {
	if p, _ := config.LookupProfile(m.Profile); p.Script {
		return legacy.MatchKey("shell-script", m.Script, "")
	}
	return legacy.MatchKey("rsync", "", m.Path)
}

func firstUpstream(m config.Mirror) string {
	if p, _ := config.LookupProfile(m.Profile); p.Script || len(m.Upstreams) == 0 {
		return ""
	}
	return m.Upstreams[0]
}

// Plan compares the old and the new configuration mirror by mirror.
func Plan(in PlanInput) *PlanResult {
	loc := in.CronLocation
	if loc == nil {
		loc = time.UTC
	}
	res := &PlanResult{Shadow: in.Config.Global.Shadow, HaveDB: in.HaveDB, HaveCron: in.HaveCron, CronTZ: loc.String()}

	cronBy := map[string][]int{}
	commentedBy := map[string][]int{}
	for i, e := range in.Cron {
		if e.Commented {
			commentedBy[e.Key()] = append(commentedBy[e.Key()], i)
		} else {
			cronBy[e.Key()] = append(cronBy[e.Key()], i)
		}
	}
	taskBy, taskByID := map[string]int{}, map[string]int{}
	for i, t := range in.Tasks {
		if _, dup := taskBy[t.Key()]; !dup {
			taskBy[t.Key()] = i
		}
		taskByID[t.ID] = i
	}
	usedCron, usedTask := map[int]bool{}, map[int]bool{}

	for mi := range in.Config.Mirrors {
		m := in.Config.Mirrors[mi]
		row := PlanRow{ID: m.ID, Mirror: &m}
		key := mirrorKey(m)
		ti, hasTask := taskBy[key]
		if !hasTask {
			ti, hasTask = taskByID[m.ID]
		}
		if hasTask && usedTask[ti] {
			hasTask = false
		}
		if hasTask {
			usedTask[ti] = true
			row.Task = &in.Tasks[ti]
		}
		cronIdx := cronBy[key]
		if len(cronIdx) == 0 && row.Task != nil {
			cronIdx = cronBy[row.Task.Key()]
		}
		for n, ci := range cronIdx {
			usedCron[ci] = true
			if n == 0 {
				row.Cron = &in.Cron[ci]
			} else {
				row.Problems = append(row.Problems, fmt.Sprintf("crontab line %d syncs the same target as line %d", in.Cron[ci].Line, row.Cron.Line))
			}
		}
		comm := commentedBy[key]
		if len(comm) == 0 && row.Task != nil {
			comm = commentedBy[row.Task.Key()]
		}
		for _, ci := range comm {
			usedCron[ci] = true
			row.Notes = append(row.Notes, fmt.Sprintf("crontab line %d is commented out", in.Cron[ci].Line))
		}
		comparePlanRow(&row, m, in.Config, loc)
		res.Rows = append(res.Rows, row)
	}

	for i := range in.Cron {
		if usedCron[i] || in.Cron[i].Commented {
			continue
		}
		e := &in.Cron[i]
		res.Rows = append(res.Rows, PlanRow{ID: "(crontab line " + fmt.Sprint(e.Line) + ")", Cron: e,
			OldSchedule: e.Schedule, OldScheduleFrom: "crontab", OldArgv: e.Argv(), OldArgvFrom: fmt.Sprintf("crontab line %d", e.Line),
			OldLock:  e.LegacyLock,
			Problems: []string{"active crontab line has no mirror in mirrors.yaml (" + strings.TrimPrefix(strings.TrimPrefix(e.Key(), "path:"), "script:") + ")"}})
	}
	for i := range in.Tasks {
		if usedTask[i] {
			continue
		}
		t := &in.Tasks[i]
		r := PlanRow{ID: t.ID, Task: t, OldSchedule: t.Schedule, OldScheduleFrom: "old DB",
			OldArgv: t.Argv(), OldArgvFrom: "old DB task", OldLock: t.LegacyLock}
		if t.Enabled {
			r.Problems = append(r.Problems, "old DB task is enabled but has no mirror in mirrors.yaml")
		} else {
			r.Notes = append(r.Notes, "old DB task is disabled and has no mirror in mirrors.yaml (not migrated)")
		}
		res.Rows = append(res.Rows, r)
	}
	return res
}

func comparePlanRow(row *PlanRow, m config.Mirror, cfg *config.Config, loc *time.Location) {
	shadow := cfg.Global.Shadow
	problem := func(f string, a ...any) { row.Problems = append(row.Problems, fmt.Sprintf(f, a...)) }
	note := func(f string, a ...any) { row.Notes = append(row.Notes, fmt.Sprintf(f, a...)) }

	newArgv, err := m.Argv(cfg.Global, firstUpstream(m))
	if err != nil {
		problem("mirrord cannot build the command: %v", err)
	}
	row.NewArgv = newArgv

	if row.Cron == nil && row.Task == nil {
		note("no old crontab line or old DB task syncs %s (new mirror)", m.Path)
		return
	}

	// Old command: the crontab line is what really runs; the old DB is
	// the old manager's copy of it.
	switch {
	case row.Cron != nil:
		row.OldArgv, row.OldArgvFrom = row.Cron.Argv(), fmt.Sprintf("crontab line %d", row.Cron.Line)
		row.OldSchedule, row.OldScheduleFrom = row.Cron.Schedule, "crontab"
		row.OldLock = row.Cron.LegacyLock
		if row.Task != nil && !slices.Equal(row.Task.Argv(), row.OldArgv) {
			note("old DB task differs from the crontab line (the crontab is what runs): %s", quoteArgv(row.Task.Argv()))
		}
	default:
		row.OldArgv, row.OldArgvFrom = row.Task.Argv(), "old DB task"
		row.OldSchedule, row.OldScheduleFrom = row.Task.Schedule, "old DB"
		row.OldLock = row.Task.LegacyLock
	}
	if newArgv != nil {
		norm, diffs := normalizeOld(row.OldArgv, newArgv, m)
		row.Diffs = diffs
		if !slices.Equal(norm, newArgv) {
			problem("command differs beyond the documented differences: %s", tokenDiff(norm, newArgv))
		}
	}

	// Schedule.
	oldLoc := loc
	if row.OldScheduleFrom == "old DB" {
		oldLoc = time.UTC
		if tz := row.Task.TZ; tz != "" && tz != "UTC" {
			if l, err := time.LoadLocation(tz); err == nil {
				oldLoc = l
			} else {
				problem("old schedule time zone %q is unknown", tz)
			}
		}
	}
	if row.OldSchedule == "" {
		problem("old schedule unknown")
	} else {
		verdict, stag, err := compareSchedules(row.OldSchedule, oldLoc, m.Schedule)
		row.ScheduleVerdict = verdict
		switch {
		case err != nil:
			problem("schedule: %v", err)
		case stag:
			row.Diffs = append(row.Diffs, DiffStagger)
			if row.Task != nil && row.OldScheduleFrom == "crontab" && strings.Join(strings.Fields(row.Task.Schedule), " ") == strings.Join(strings.Fields(m.Schedule), " ") {
				row.ScheduleVerdict += " (= old DB schedule)"
			}
		case verdict != "same fires":
			problem("schedule changes: %s", verdict)
		}
	}

	// Lock.
	switch {
	case row.Cron != nil && row.Cron.LegacyLock != "":
		if m.LegacyLock != row.Cron.LegacyLock {
			problem("the crontab line holds flock %s but legacy_lock is %q: cron and mirrord could overlap", row.Cron.LegacyLock, m.LegacyLock)
		}
	case row.Cron != nil:
		if m.LegacyLock != "" {
			from := ""
			if row.Task != nil && row.Task.LegacyLock == m.LegacyLock {
				from = " (as the old DB)"
			}
			note("legacy_lock %s%s is not taken by the crontab line, so it does not keep cron and mirrord apart", m.LegacyLock, from)
		}
	case row.Task.LegacyLock != m.LegacyLock:
		note("legacy_lock %q, old DB %q", m.LegacyLock, row.Task.LegacyLock)
	}

	// Trace.
	newTrace := ""
	if m.Trace != nil {
		newTrace = filepath.Join(m.Path, m.Trace.File)
	}
	if row.Cron != nil && row.Cron.Trace != "" {
		if filepath.Clean(row.Cron.Trace) != newTrace {
			problem("the crontab line writes trace %s, mirrord writes %q", row.Cron.Trace, newTrace)
		}
	} else if newTrace != "" && row.Cron != nil && !isScript(m) {
		note("mirrord writes trace %s; the crontab line did not", newTrace)
	}

	// Path (scripts are matched by script path, so compare the directory).
	if row.Task != nil && isScript(m) && row.Task.Destination != "" &&
		filepath.Clean(strings.TrimRight(row.Task.Destination, "/")) != m.Path {
		problem("old destination %s, new path %s", row.Task.Destination, m.Path)
	}

	slices.Sort(row.Diffs)

	// Who runs it.
	cronActive := row.Cron != nil
	switch {
	case cronActive && m.Enabled && !shadow:
		if row.Cron.LegacyLock != "" && row.Cron.LegacyLock == m.LegacyLock {
			note("crontab line %d and mirrord both schedule it; the shared flock serialises them — comment the line out", row.Cron.Line)
		} else {
			problem("crontab line %d is active and mirrord (not in shadow mode) runs it too, with no shared lock", row.Cron.Line)
		}
	case !cronActive && !m.Enabled && (row.Task == nil || !row.Task.Enabled):
		note("nothing schedules this mirror (no active crontab line, old DB task off, disabled in mirrors.yaml)")
	}
	// The old manager's own scheduler/worker runs enabled tasks too, and its
	// worker never takes legacy_lock (MIGRATION 0.1): no flock keeps it apart.
	if row.Task != nil && row.Task.Enabled && !row.Task.Paused && m.Enabled && !shadow {
		problem("the old manager's task is enabled and not paused, and mirrord (not in shadow mode) runs it too; the old worker takes no shared lock — disable the task in the old panel (MIGRATION 2.2)")
	}
	if row.Task != nil && row.Task.Paused {
		note("paused in the old DB; pause it again with `mirrord ctl pause %s`", m.ID)
	}
}

func isScript(m config.Mirror) bool {
	p, _ := config.LookupProfile(m.Profile)
	return p.Script
}

var daemonSrcRe = regexp.MustCompile(`^(?:rsync://)?([A-Za-z0-9.-]+)::([A-Za-z0-9._/~+-]*)$`)

// normalizeOld applies the documented differences to the old argv so it can
// be compared with mirrord's argv byte for byte. It returns the rewritten
// argv and the differences it applied.
func normalizeOld(old, newArgv []string, m config.Mirror) ([]string, []string) {
	var diffs []string
	a := slices.Clone(old)
	if isScript(m) {
		if len(a) == 2 && a[0] == "/bin/sh" {
			return a[1:], []string{DiffScriptExec}
		}
		return a, nil
	}
	n := len(a)
	if n < 3 || len(newArgv) < 3 {
		return a, nil
	}
	if !strings.HasSuffix(a[n-1], "/") && newArgv[len(newArgv)-1] == a[n-1]+"/" {
		a[n-1] += "/"
		diffs = append(diffs, DiffDestSlash)
	}
	if mm := daemonSrcRe.FindStringSubmatch(a[n-2]); mm != nil {
		a[n-2] = "rsync://" + mm[1] + "/" + mm[2]
		diffs = append(diffs, DiffDaemonURL)
	}
	idx := func(s []string, pred func(string) bool) int { return slices.IndexFunc(s, pred) }
	isBw := func(s string) bool { return strings.HasPrefix(s, "--bwlimit=") }
	isStats := func(s string) bool { return s == "--stats" }
	if bi, si := idx(a, isBw), idx(a, isStats); bi > si && si >= 0 {
		bw := a[bi]
		a = slices.Delete(a, bi, bi+1)
		a = slices.Insert(a, si, bw)
		diffs = append(diffs, DiffBwlimitOrder)
	}
	isTimeout := func(s string) bool { return strings.HasPrefix(s, "--timeout=") }
	if idx(a, isTimeout) < 0 {
		if ti := idx(newArgv, isTimeout); ti >= 0 {
			at := idx(a, isBw)
			if at < 0 {
				at = idx(a, isStats)
			}
			if at >= 0 {
				a = slices.Insert(a, at, newArgv[ti])
				diffs = append(diffs, DiffTimeout)
			}
		}
	}
	// D7: the flag block (between the excludes and the source) loses -a's
	// owner/group/device options. D6/D7 apply only to an argv mirrord built
	// with them (it always does; tests may pass a synthetic one).
	if slices.Contains(newArgv, "--chmod=ug-s") {
		first := 1
		for first < len(a)-2 && strings.HasPrefix(a[first], "--exclude=") {
			first++
		}
		flags := a[first : len(a)-2]
		if h := config.HardenFlags(flags); !slices.Equal(h, flags) {
			a = slices.Concat(a[:first], h, a[len(a)-2:])
			diffs = append(diffs, DiffNoOwner)
		}
	}
	// D6: --safe-links/--chmod=ug-s after the profile tail, before
	// --timeout/--bwlimit/--stats (the order of config.Mirror.Argv).
	if add := config.SafetyFlags(a); len(add) > 0 {
		at := idx(a, func(s string) bool { return isTimeout(s) || isBw(s) || isStats(s) })
		if at >= 0 && slices.Contains(newArgv, "--chmod=ug-s") && !slices.Contains(a, "--chmod=ug-s") {
			a = slices.Insert(a, at, add...)
			diffs = append(diffs, DiffSafety)
		}
	}
	if m.Trace != nil {
		tx := "--exclude=/" + m.Trace.File
		if slices.Contains(newArgv, tx) && !slices.Contains(a, tx) {
			i := 1
			for i < len(a) && strings.HasPrefix(a[i], "--exclude=") {
				i++
			}
			a = slices.Insert(a, i, tx)
			diffs = append(diffs, DiffTraceExclude)
		}
	}
	return a, diffs
}

// scheduleRef is the fixed start of the fire comparison (a Monday).
var scheduleRef = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)

const (
	scheduleHorizon  = 366 * 24 * time.Hour
	scheduleMaxFires = 20000
)

func fires(expr string, loc *time.Location) ([]time.Time, error) {
	s, err := config.ParseSchedule(expr)
	if err != nil {
		return nil, err
	}
	if spec, ok := s.(*cron.SpecSchedule); ok {
		spec.Location = loc
	}
	var out []time.Time
	end := scheduleRef.Add(scheduleHorizon)
	for t := s.Next(scheduleRef.Add(-time.Second)); !t.IsZero() && t.Before(end) && len(out) < scheduleMaxFires; t = s.Next(t) {
		out = append(out, t.UTC())
	}
	return out, nil
}

// compareSchedules compares the fires of the old schedule (evaluated in
// oldLoc) with the new one (UTC) over a year. stagger is true when every
// fire is shifted by the same offset of less than an hour.
func compareSchedules(old string, oldLoc *time.Location, new string) (verdict string, stagger bool, err error) {
	of, err := fires(old, oldLoc)
	if err != nil {
		return "", false, fmt.Errorf("old %v", err)
	}
	nf, err := fires(new, time.UTC)
	if err != nil {
		return "", false, fmt.Errorf("new %v", err)
	}
	if slices.EqualFunc(of, nf, time.Time.Equal) {
		return "same fires", false, nil
	}
	if len(of) == len(nf) && len(of) > 0 {
		d := nf[0].Sub(of[0])
		same := true
		for i := range of {
			if nf[i].Sub(of[i]) != d {
				same = false
				break
			}
		}
		if same && d > -time.Hour && d < time.Hour {
			return "staggered " + fmtShift(d), true, nil
		}
		if same {
			return "every fire shifted by " + fmtShift(d) + " (more than a stagger)", false, nil
		}
	}
	return fmt.Sprintf("different fires (%d/year before, %d/year after)", len(of), len(nf)), false, nil
}

func fmtShift(d time.Duration) string {
	sign := "+"
	if d < 0 {
		sign, d = "-", -d
	}
	if d%time.Minute == 0 && d < time.Hour {
		return fmt.Sprintf("%s%dm", sign, int(d/time.Minute))
	}
	return sign + strings.TrimSuffix(strings.TrimSuffix(d.String(), "0s"), "0m")
}

// tokenDiff renders the token-level difference of a → b as "-x +y" pairs
// around the common subsequence.
func tokenDiff(a, b []string) string {
	n, m := len(a), len(b)
	l := make([][]int, n+1)
	for i := range l {
		l[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				l[i][j] = l[i+1][j+1] + 1
			} else {
				l[i][j] = max(l[i+1][j], l[i][j+1])
			}
		}
	}
	var del, add []string
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			i++
			j++
		case j < m && (i == n || l[i][j+1] >= l[i+1][j]):
			add = append(add, quoteArg(b[j]))
			j++
		default:
			del = append(del, quoteArg(a[i]))
			i++
		}
	}
	var out []string
	if len(del) > 0 {
		out = append(out, "only old: "+strings.Join(del, " "))
	}
	if len(add) > 0 {
		out = append(out, "only new: "+strings.Join(add, " "))
	}
	if len(out) == 0 {
		return "same tokens"
	}
	return strings.Join(out, "; ")
}

func quoteArg(a string) string {
	if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=,+@%~") == "" {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

func quoteArgv(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = quoteArg(a)
	}
	return strings.Join(q, " ")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Write prints the plan: one block per mirror, then a summary and the
// legend of the documented differences that occurred.
func (p *PlanResult) Write(w io.Writer) {
	src := []string{}
	if p.HaveCron {
		src = append(src, "crontab (cron time zone "+p.CronTZ+")")
	}
	if p.HaveDB {
		src = append(src, "old DB")
	}
	if len(src) == 0 {
		src = append(src, "nothing (give -crontab and/or -old-db)")
	}
	mode := "live"
	if p.Shadow {
		mode = "shadow"
	}
	fmt.Fprintf(w, "mirrord migrate plan: old = %s; new = mirrors.yaml (mode %s, schedules UTC)\n", strings.Join(src, " + "), mode)
	used := map[string]bool{}
	counts := map[string]int{}
	for _, r := range p.Rows {
		st := r.Status()
		counts[st]++
		fmt.Fprintf(w, "\n[%s] %s\n", st, r.ID)
		if m := r.Mirror; m != nil {
			fmt.Fprintf(w, "  path      %s (volume %s, profile %s)\n", m.Path, m.Volume, m.Profile)
		} else if r.Task != nil {
			fmt.Fprintf(w, "  path      %s (old DB)\n", orDash(r.Task.Destination))
		} else if r.Cron != nil {
			fmt.Fprintf(w, "  path      %s (crontab)\n", orDash(r.Cron.Destination+r.Cron.Script))
		}
		var old []string
		if r.Cron != nil {
			old = append(old, fmt.Sprintf("crontab line %d active", r.Cron.Line))
		} else if p.HaveCron {
			old = append(old, "no active crontab line")
		}
		if r.Task != nil {
			s := "old DB disabled"
			if r.Task.Enabled {
				s = "old DB enabled"
			}
			old = append(old, s)
		} else if p.HaveDB {
			old = append(old, "no old DB task")
		}
		newState := "-"
		if r.Mirror != nil {
			newState = "disabled"
			if r.Mirror.Enabled {
				newState = "enabled"
			}
		}
		fmt.Fprintf(w, "  enabled   old: %s | new: %s\n", orDash(strings.Join(old, ", ")), newState)
		newSched := "-"
		if r.Mirror != nil {
			newSched = fmt.Sprintf("%q", r.Mirror.Schedule)
		}
		oldSched := "-"
		if r.OldSchedule != "" {
			oldSched = fmt.Sprintf("%q (%s)", r.OldSchedule, r.OldScheduleFrom)
		}
		fmt.Fprintf(w, "  schedule  old %s | new %s", oldSched, newSched)
		if r.ScheduleVerdict != "" {
			fmt.Fprintf(w, ": %s", r.ScheduleVerdict)
		}
		fmt.Fprintln(w)
		newLock := "-"
		if r.Mirror != nil {
			newLock = orDash(r.Mirror.LegacyLock)
		}
		fmt.Fprintf(w, "  lock      old %s | new %s\n", orDash(r.OldLock), newLock)
		if r.OldArgv != nil {
			fmt.Fprintf(w, "  old argv  %s   [%s]\n", quoteArgv(r.OldArgv), r.OldArgvFrom)
		}
		if r.NewArgv != nil {
			fmt.Fprintf(w, "  new argv  %s\n", quoteArgv(r.NewArgv))
		}
		if len(r.Diffs) > 0 {
			fmt.Fprintf(w, "  expected  %s\n", strings.Join(r.Diffs, " "))
			for _, d := range r.Diffs {
				used[d] = true
			}
		}
		for _, n := range r.Notes {
			fmt.Fprintf(w, "  note      %s\n", n)
		}
		for _, e := range r.Problems {
			fmt.Fprintf(w, "  UNEXPECTED %s\n", e)
		}
	}
	fmt.Fprintf(w, "\n%d rows: %d ok, %d with notes, %d UNEXPECTED\n", len(p.Rows), counts["OK"], counts["NOTE"], counts["UNEXPECTED"])
	if len(used) > 0 {
		fmt.Fprintln(w, "documented differences (expected):")
		keys := make([]string, 0, len(used))
		for k := range used {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %s  %s\n", k, DiffText[k])
		}
	}
}
