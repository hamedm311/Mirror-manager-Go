package migrate

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/legacy"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// DefaultTolerance pairs a shadow decision with an old run that started up
// to this far away (covers the S1 stagger of up to 47 min and cron/tick
// jitter).
const DefaultTolerance = time.Hour

// OldRun is one run the old system really made.
type OldRun struct {
	At     time.Time
	Source string // "cron log" | "old DB job <id>"
	Key    string // legacy.MatchKey of the command
	What   string // command or task for unmatched runs
}

// CronRun is one cron log "CMD (…)" line that started a sync.
type CronRun struct {
	At    time.Time
	Entry legacy.CronEntry
}

// ParseCronLog reads cron's log (syslog, /var/log/cron, journalctl
// output) and returns the sync commands it started. Timestamps are either
// RFC 3339 at the start of the line or the classic "Jan _2 15:04:05" form,
// read in loc; the classic form has no year, so it is the year of `to`,
// or the year before when that would put it more than a day after `to`.
func ParseCronLog(r io.Reader, loc *time.Location, to time.Time) ([]CronRun, error) {
	if loc == nil {
		loc = time.UTC
	}
	var out []CronRun
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		i := strings.Index(line, "CMD (")
		j := strings.LastIndexByte(line, ')')
		if i < 0 || j < i+5 {
			continue
		}
		at, ok := logTime(line, loc, to)
		if !ok {
			continue
		}
		e, ok := legacy.ParseCommand(line[i+5 : j])
		if !ok {
			continue
		}
		out = append(out, CronRun{At: at, Entry: e})
	}
	return out, sc.Err()
}

func logTime(line string, loc *time.Location, to time.Time) (time.Time, bool) {
	if f, _, _ := strings.Cut(line, " "); len(f) >= 19 && f[4] == '-' {
		for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999-0700", "2006-01-02T15:04:05"} {
			if t, err := time.ParseInLocation(l, f, loc); err == nil {
				return t.UTC(), true
			}
		}
		return time.Time{}, false
	}
	if len(line) < 15 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("Jan _2 15:04:05", line[:15], loc)
	if err != nil {
		return time.Time{}, false
	}
	y := to.In(loc).Year()
	t = time.Date(y, t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc)
	if t.After(to.Add(24 * time.Hour)) {
		t = t.AddDate(-1, 0, 0)
	}
	return t.UTC(), true
}

// ShadowInput is what ShadowReport compares.
type ShadowInput struct {
	Config    *config.Config
	Shadow    []store.Run // runs of mirrord.db queued in the window
	Tasks     []legacy.Task
	Jobs      []legacy.Job
	CronRuns  []CronRun
	From, To  time.Time
	Tolerance time.Duration
}

// ShadowRow is the comparison of one mirror.
type ShadowRow struct {
	ID       string
	Enabled  bool
	Would    []time.Time // shadow decisions
	Ran      []OldRun    // old runs
	Matched  int
	Missed   []OldRun    // old ran, mirrord would not have
	Extra    []time.Time // mirrord would have run, old did not
	Disabled bool        // disabled in mirrors.yaml: shadow cannot predict it
}

// ShadowResult is the whole report.
type ShadowResult struct {
	From, To  time.Time
	Tolerance time.Duration
	Shadow    bool // config currently in shadow mode
	Rows      []ShadowRow
	Unmatched []OldRun // old runs of targets no mirror syncs
	Decisions int      // shadow decisions in the window
	OldRuns   int
}

// Problems counts mirrors with missed or extra runs plus unmatched old runs.
func (r *ShadowResult) Problems() int {
	n := len(r.Unmatched)
	for _, row := range r.Rows {
		if !row.Disabled && (len(row.Missed) > 0 || len(row.Extra) > 0) {
			n++
		}
	}
	return n
}

// ShadowReport pairs the agent's shadow decisions with the old runs of each
// mirror. Only scheduler decisions (trigger shadow, requested by the
// scheduler) and old scheduled runs (cron, old jobs with trigger schedule
// and not dry-run) take part. Unpaired entries closer than the tolerance to
// either end of the window are not reported (their partner may lie outside).
func ShadowReport(in ShadowInput) *ShadowResult {
	tol := in.Tolerance
	if tol <= 0 {
		tol = DefaultTolerance
	}
	res := &ShadowResult{From: in.From, To: in.To, Tolerance: tol, Shadow: in.Config.Global.Shadow}
	byKey := map[string]string{}
	for _, m := range in.Config.Mirrors {
		byKey[mirrorKey(m)] = m.ID
	}
	ids := map[string]bool{}
	for _, m := range in.Config.Mirrors {
		ids[m.ID] = true
	}
	resolve := func(key, legacyID string) string {
		if id, ok := byKey[key]; ok {
			return id
		}
		if ids[legacyID] {
			return legacyID
		}
		return ""
	}
	inWindow := func(t time.Time) bool { return !t.Before(in.From) && t.Before(in.To) }

	ran := map[string][]OldRun{}
	taskByID := map[int64]legacy.Task{}
	for _, t := range in.Tasks {
		taskByID[t.TaskID] = t
	}
	for _, j := range in.Jobs {
		if j.Trigger != "schedule" || j.DryRun {
			continue
		}
		at := j.StartedAt
		if at.IsZero() {
			at = j.QueuedAt
		}
		if !inWindow(at) {
			continue
		}
		t, ok := taskByID[j.TaskID]
		o := OldRun{At: at, Source: fmt.Sprintf("old DB job %d", j.ID), Key: t.Key(), What: fmt.Sprintf("task %d", j.TaskID)}
		res.OldRuns++
		id := ""
		if ok {
			id = resolve(t.Key(), t.ID)
			o.What = t.ID
		}
		if id == "" {
			res.Unmatched = append(res.Unmatched, o)
			continue
		}
		ran[id] = append(ran[id], o)
	}
	for _, c := range in.CronRuns {
		if !inWindow(c.At) {
			continue
		}
		res.OldRuns++
		o := OldRun{At: c.At, Source: "cron log", Key: c.Entry.Key(), What: c.Entry.Command}
		if id := resolve(o.Key, ""); id != "" {
			ran[id] = append(ran[id], o)
		} else {
			res.Unmatched = append(res.Unmatched, o)
		}
	}
	would := map[string][]time.Time{}
	for _, r := range in.Shadow {
		if r.Trigger != store.TriggerShadow || r.RequestedBy != "scheduler" {
			continue
		}
		at := time.Unix(r.QueuedAt, 0).UTC()
		if !inWindow(at) {
			continue
		}
		res.Decisions++
		would[r.MirrorID] = append(would[r.MirrorID], at)
	}

	nearEdge := func(t time.Time) bool { return t.Sub(in.From) < tol || in.To.Sub(t) < tol }
	for _, m := range in.Config.Mirrors {
		row := ShadowRow{ID: m.ID, Enabled: m.Enabled, Disabled: !m.Enabled, Would: would[m.ID], Ran: ran[m.ID]}
		slices.SortFunc(row.Ran, func(a, b OldRun) int { return a.At.Compare(b.At) })
		slices.SortFunc(row.Would, time.Time.Compare)
		used := make([]bool, len(row.Ran))
		for _, w := range row.Would {
			best := -1
			for i, o := range row.Ran {
				if used[i] {
					continue
				}
				d := o.At.Sub(w)
				if d < 0 {
					d = -d
				}
				if d <= tol && (best < 0 || d < absDur(row.Ran[best].At.Sub(w))) {
					best = i
				}
			}
			if best >= 0 {
				used[best] = true
				row.Matched++
			} else if !nearEdge(w) {
				row.Extra = append(row.Extra, w)
			}
		}
		for i, o := range row.Ran {
			if !used[i] && !nearEdge(o.At) {
				row.Missed = append(row.Missed, o)
			}
		}
		res.Rows = append(res.Rows, row)
	}
	slices.SortFunc(res.Unmatched, func(a, b OldRun) int { return a.At.Compare(b.At) })
	return res
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

const tsLayout = "2006-01-02 15:04Z"

// Write prints the report.
func (r *ShadowResult) Write(w io.Writer) {
	fmt.Fprintf(w, "mirrord migrate shadow-report: %s .. %s (UTC), tolerance %s\n",
		r.From.UTC().Format(tsLayout), r.To.UTC().Format(tsLayout), r.Tolerance)
	fmt.Fprintf(w, "shadow decisions: %d, old runs: %d\n", r.Decisions, r.OldRuns)
	if !r.Shadow {
		fmt.Fprintln(w, "warning: mirrord.yaml is not in shadow mode now (shadow: false)")
	}
	if r.Decisions == 0 {
		fmt.Fprintln(w, "warning: no shadow decisions in the window: was the agent running with shadow: true and the mirrors enabled?")
	}
	fmt.Fprintf(w, "\n%-22s %-8s %6s %6s %7s %6s %5s\n", "MIRROR", "STATUS", "WOULD", "RAN", "MATCHED", "MISSED", "EXTRA")
	for _, row := range r.Rows {
		st := "OK"
		switch {
		case row.Disabled && len(row.Ran) > 0:
			st = "DISABLED"
		case row.Disabled:
			st = "off"
		case len(row.Missed) > 0 || len(row.Extra) > 0:
			st = "DIFF"
		}
		fmt.Fprintf(w, "%-22s %-8s %6d %6d %7d %6d %5d\n", row.ID, st, len(row.Would), len(row.Ran), row.Matched, len(row.Missed), len(row.Extra))
	}
	for _, row := range r.Rows {
		if row.Disabled {
			if len(row.Ran) > 0 {
				fmt.Fprintf(w, "\n%s: disabled in mirrors.yaml, so shadow mode cannot predict its %d old run(s); enable it (shadow: true keeps it from running)\n", row.ID, len(row.Ran))
			}
			continue
		}
		if len(row.Missed) == 0 && len(row.Extra) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s:\n", row.ID)
		for _, o := range row.Missed {
			fmt.Fprintf(w, "  missed  %s  old system ran it (%s), mirrord would not have\n", o.At.UTC().Format(tsLayout), o.Source)
		}
		for _, t := range row.Extra {
			fmt.Fprintf(w, "  extra   %s  mirrord would have run it, the old system did not\n", t.UTC().Format(tsLayout))
		}
	}
	if len(r.Unmatched) > 0 {
		fmt.Fprintln(w, "\nold runs of targets no mirror in mirrors.yaml syncs:")
		for _, o := range r.Unmatched {
			fmt.Fprintf(w, "  %s  %s: %s\n", o.At.UTC().Format(tsLayout), o.Source, o.What)
		}
	}
	fmt.Fprintf(w, "\n%d problem(s)\n", r.Problems())
}
