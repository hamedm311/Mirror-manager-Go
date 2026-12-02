package migrate

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/legacy"
)

// expectedDiffs are the documented differences of the 22 old tasks
// (docs/adr/0001-rsync-profiles.md table, plus the S1 stagger of the
// deploy/examples schedules).
var expectedDiffs = map[string]string{
	"ubuntu":          "D5 S1",
	"ubuntu-releases": "D5 S1",
	"almalinux":       "D1 D2 D6",
	"epel":            "D1 D2 D6",
	"cloudlinux":      "D1 D2 D6 D7",
	"cloudlinux-swng": "D1 D2 D6 D7",
	"plesk-linux":     "D1 D2 D6 D7",
	"plesk-win":       "D1 D2 D6 D7",
	"mariadb":         "D1 D2 D3 D6 D7",
	"debian":          "D1 D4 D6 D7 S1",
	"debian-security": "D1 D6 D7 S1",
	"debian-cd":       "D1 D6 D7 S1",
	"linuxmint":       "D1 D3 D6 D7 S1",
	"linuxmint-iso":   "D1 D3 D6 D7 S1",
	"raspbian":        "D1 D3 D6 D7 S1",
	"manjaro":         "D1 D3 D6 D7 S1",
	"freebsd":         "D1 D3 D6 D7 S1",
	"gentoo":          "D1 D3 D6 D7 S1",
	"gentoo-portage":  "D1 D3 D6 D7 S1",
	"archlinux":       "D1 D2 D6",
	"kali":            "D1 D2 D3 D6",
	"kali-images":     "D1 D2 D3 D6",
}

// TestPlanExamplesAgainstOldCrontab: the shipped example config reproduces
// the 22 old cron lines with exactly the documented differences.
func TestPlanExamplesAgainstOldCrontab(t *testing.T) {
	cfg, err := config.Load("../../deploy/examples")
	must(t, err)
	cron, err := legacy.ReadCrontab("../config/testdata/legacy_crontab.txt")
	must(t, err)
	res := Plan(PlanInput{Config: cfg, Cron: cron, HaveCron: true})
	if n := res.Unexpected(); n != 0 {
		var b bytes.Buffer
		res.Write(&b)
		t.Fatalf("%d unexpected rows:\n%s", n, b.String())
	}
	if len(res.Rows) != 22 {
		t.Fatalf("%d rows, want 22", len(res.Rows))
	}
	for _, r := range res.Rows {
		if r.Cron == nil {
			t.Errorf("%s: no crontab line matched", r.ID)
		}
		if got := strings.Join(r.Diffs, " "); got != expectedDiffs[r.ID] {
			t.Errorf("%s: diffs %q, want %q", r.ID, got, expectedDiffs[r.ID])
		}
	}
}

func planFixture(t *testing.T) (*config.Config, []legacy.CronEntry, []legacy.Task) {
	t.Helper()
	cfg, err := config.Load("testdata/plan")
	must(t, err)
	cron, err := legacy.ReadCrontab("testdata/plan/crontab")
	must(t, err)
	o := newOldDB(t)
	o.add(oldTask{name: "raspbian", source: "archive.raspbian.org::archive", dest: "/mnt2/raspbian",
		flags: `["-avH","--numeric-ids","--partial","--delete-after","--delay-updates","--timeout=600"]`, sched: "5 */12 * * *", enabled: true})
	o.add(oldTask{name: "ubuntu", adapter: "shell-script", source: "rsync://archive.ubuntu.com/ubuntu/", dest: "/mnt/ubuntu",
		script: "/root/archive.sh", sched: "10 */6 * * *", enabled: true, paused: true})
	o.add(oldTask{name: "orphan", source: "rsync://o.example.org/o/", dest: "/mnt/orphan", flags: `["-a"]`, sched: "0 1 * * *", enabled: true})
	o.add(oldTask{name: "old-off", source: "rsync://x.example.org/x/", dest: "/mnt/old-off", flags: `["-a"]`, sched: "0 2 * * *"})
	tasks, err := legacy.ReadTasks(o.path)
	must(t, err)
	return cfg, cron, tasks
}

func TestPlanGolden(t *testing.T) {
	cfg, cron, tasks := planFixture(t)
	res := Plan(PlanInput{Config: cfg, Cron: cron, HaveCron: true, Tasks: tasks, HaveDB: true})
	var b bytes.Buffer
	res.Write(&b)
	golden(t, "testdata/plan/plan.golden", b.String())

	want := map[string]string{
		"debian": "OK", "kali": "UNEXPECTED", "almalinux": "UNEXPECTED", "epel": "UNEXPECTED",
		"ubuntu": "NOTE", "raspbian": "NOTE", "fresh": "NOTE",
		"(crontab line 9)": "UNEXPECTED", "orphan": "UNEXPECTED", "old-off": "NOTE",
	}
	if len(res.Rows) != len(want) {
		t.Fatalf("%d rows, want %d", len(res.Rows), len(want))
	}
	for _, r := range res.Rows {
		if r.Status() != want[r.ID] {
			t.Errorf("%s: %s, want %s (problems %q, notes %q)", r.ID, r.Status(), want[r.ID], r.Problems, r.Notes)
		}
	}
	if res.Unexpected() != 5 {
		t.Errorf("unexpected = %d", res.Unexpected())
	}
}

func TestPlanLiveModeDoubleRun(t *testing.T) {
	cfg, cron, _ := planFixture(t)
	cfg.Global.Shadow = false
	for i := range cfg.Mirrors {
		cfg.Mirrors[i].Enabled = true
	}
	res := Plan(PlanInput{Config: cfg, Cron: cron, HaveCron: true})
	find := func(id string) PlanRow {
		i := slices.IndexFunc(res.Rows, func(r PlanRow) bool { return r.ID == id })
		if i < 0 {
			t.Fatalf("no row %s", id)
		}
		return res.Rows[i]
	}
	// debian: cron without flock and mirrord both run it.
	if r := find("debian"); !slices.ContainsFunc(r.Problems, func(p string) bool { return strings.Contains(p, "no shared lock") }) {
		t.Errorf("debian problems = %q", r.Problems)
	}
	// epel: shared flock serialises; only a note about the cron line (the
	// schedule change stays a problem).
	r := find("epel")
	if !slices.ContainsFunc(r.Notes, func(p string) bool { return strings.Contains(p, "shared flock") }) ||
		slices.ContainsFunc(r.Problems, func(p string) bool { return strings.Contains(p, "no shared lock") }) {
		t.Errorf("epel notes %q problems %q", r.Notes, r.Problems)
	}
}

// TestPlanLiveModeOldManagerTask: with the crontab lines commented out, an
// enabled old DB task is still run by the old scheduler/worker, which takes
// no flock — a live mirrord on the same mirror is UNEXPECTED.
func TestPlanLiveModeOldManagerTask(t *testing.T) {
	cfg, _, tasks := planFixture(t)
	cfg.Global.Shadow = false
	for i := range cfg.Mirrors {
		cfg.Mirrors[i].Enabled = true
	}
	res := Plan(PlanInput{Config: cfg, HaveCron: true, Tasks: tasks, HaveDB: true}) // empty crontab
	byID := map[string]PlanRow{}
	for _, r := range res.Rows {
		byID[r.ID] = r
	}
	oldMgr := func(r PlanRow) bool {
		return slices.ContainsFunc(r.Problems, func(p string) bool { return strings.Contains(p, "old manager's task is enabled") })
	}
	if r := byID["raspbian"]; !oldMgr(r) {
		t.Errorf("raspbian (old task enabled, mirrord live): problems %q", r.Problems)
	}
	if r := byID["ubuntu"]; oldMgr(r) { // paused in the old DB
		t.Errorf("ubuntu (old task paused): problems %q", r.Problems)
	}
	// Shadow mode: the old manager is supposed to run it.
	cfg.Global.Shadow = true
	res = Plan(PlanInput{Config: cfg, HaveCron: true, Tasks: tasks, HaveDB: true})
	for _, r := range res.Rows {
		if oldMgr(r) {
			t.Errorf("%s flagged in shadow mode: %q", r.ID, r.Problems)
		}
	}
}

func TestCompareSchedules(t *testing.T) {
	tehran, err := time.LoadLocation("Asia/Tehran")
	must(t, err)
	tests := []struct {
		old     string
		loc     *time.Location
		new     string
		verdict string
		stagger bool
	}{
		{"0   0,12 * * *", time.UTC, "0 0,12 * * *", "same fires", false},
		{"0 */12 * * *", time.UTC, "0 0,12 * * *", "same fires", false},
		{"0 */12 * * *", time.UTC, "47 */12 * * *", "staggered +47m", true},
		{"30 */6 * * *", time.UTC, "10 */6 * * *", "staggered -20m", true},
		{"0 0,12 * * *", time.UTC, "0 1,13 * * *", "", false}, // one hour: not a stagger
		{"0 */12 * * *", time.UTC, "0 */6 * * *", "", false},
		{"30 3 * * *", tehran, "0 0 * * *", "same fires", false}, // 03:30 +0330 == 00:00 UTC
		{"0 0 * * 7", time.UTC, "0 0 * * 0", "same fires", false},
	}
	for _, tt := range tests {
		v, st, err := compareSchedules(tt.old, tt.loc, tt.new)
		must(t, err)
		if st != tt.stagger || (tt.verdict != "" && v != tt.verdict) || (tt.verdict == "" && (v == "same fires" || st)) {
			t.Errorf("%q→%q: %q stagger=%v", tt.old, tt.new, v, st)
		}
	}
	if _, _, err := compareSchedules("bad", time.UTC, "0 0 * * *"); err == nil {
		t.Error("bad schedule accepted")
	}
}

func TestNormalizeOld(t *testing.T) {
	m := config.Mirror{ID: "x", Path: "/mnt/x", Profile: "legacy-debian",
		Trace: &config.Trace{File: "t/host"}}
	old := []string{"/usr/bin/rsync", "--exclude=a", "-avH", "--stats", "--bwlimit=100", "h::m", "/mnt/x"}
	newArgv := []string{"/usr/bin/rsync", "--exclude=a", "--exclude=/t/host", "-rlptvH", "--safe-links", "--chmod=ug-s", "--timeout=600", "--bwlimit=100", "--stats", "rsync://h/m", "/mnt/x/"}
	got, diffs := normalizeOld(old, newArgv, m)
	if !slices.Equal(got, newArgv) {
		t.Errorf("normalized %q\nwant       %q", got, newArgv)
	}
	slices.Sort(diffs)
	if want := []string{"D1", "D2", "D3", "D4", "D6", "D7", "O1"}; !slices.Equal(diffs, want) {
		t.Errorf("diffs %q, want %q", diffs, want)
	}
	if d := tokenDiff([]string{"a", "b", "c"}, []string{"a", "x", "c", "d"}); d != "only old: b; only new: x d" {
		t.Errorf("tokenDiff = %q", d)
	}
}
