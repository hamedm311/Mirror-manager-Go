package migrate

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/legacy"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func TestParseCronLog(t *testing.T) {
	to := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	log := strings.Join([]string{
		`Jan  2 00:00:01 host CRON[101]: (root) CMD (/usr/bin/rsync -avH --stats h::debian /mnt2/debian/ && date -u > /mnt2/debian/t)`,
		`Dec 31 12:00:01 host CROND[102]: (root) CMD (/usr/bin/flock -n /var/run/a.lock -c "/usr/bin/rsync -a rsync://h/a/ /mnt/a/")`,
		`2026-01-02T06:00:01.123456+03:30 host CRON[103]: (root) CMD (/root/archive.sh)`,
		`Jan  2 00:05:01 host CRON[104]: (root) CMD (/usr/local/bin/backup)`,
		`Jan  2 00:05:01 host CRON[105]: (root) session opened for user root`,
		`garbage CMD (`,
	}, "\n")
	runs, err := ParseCronLog(strings.NewReader(log), time.UTC, to)
	must(t, err)
	if len(runs) != 3 {
		t.Fatalf("runs = %+v", runs)
	}
	want := []struct {
		at  time.Time
		key string
	}{
		{time.Date(2026, 1, 2, 0, 0, 1, 0, time.UTC), "path:/mnt2/debian"},
		{time.Date(2025, 12, 31, 12, 0, 1, 0, time.UTC), "path:/mnt/a"}, // year before `to`
		{time.Date(2026, 1, 2, 2, 30, 1, 123456000, time.UTC), "script:/root/archive.sh"},
	}
	for i, w := range want {
		if !runs[i].At.Equal(w.at) || runs[i].Entry.Key() != w.key {
			t.Errorf("run %d = %v %s, want %v %s", i, runs[i].At, runs[i].Entry.Key(), w.at, w.key)
		}
	}
}

func shadowConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("testdata/plan")
	must(t, err)
	return cfg
}

func TestShadowReport(t *testing.T) {
	cfg := shadowConfig(t)
	for i := range cfg.Mirrors {
		if cfg.Mirrors[i].ID != "fresh" {
			cfg.Mirrors[i].Enabled = true
		}
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(48 * time.Hour)
	at := func(h, m int) time.Time { return from.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }

	// The agent's shadow decisions, in a real store.
	st, err := store.Open(filepath.Join(t.TempDir(), "mirrord.db"), false)
	must(t, err)
	defer st.Close()
	ctx := context.Background()
	shadow := func(id string, t0 time.Time, by string) {
		_, err := st.Enqueue(ctx, store.NewRun{MirrorID: id, Trigger: store.TriggerShadow, QueuedAt: t0.Unix(), RequestedBy: by})
		must(t, err)
	}
	// debian "7 */12": four fires in the window.
	for _, h := range []int{0, 12, 24, 36} {
		shadow("debian", at(h, 7), "scheduler")
	}
	shadow("debian", at(5, 0), "ctl:root") // manual shadow run: ignored
	// ubuntu "10 */6": decided at 06:10 and 12:10 only.
	shadow("ubuntu", at(6, 10), "scheduler")
	shadow("ubuntu", at(12, 10), "scheduler")
	shadow("epel", at(13, 45), "scheduler") // old ran at 12:30: 75 min off, so missed + extra
	runs, err := st.ListQueuedBetween(ctx, from.Unix(), to.Unix(), store.TriggerShadow)
	must(t, err)

	// Old system: cron log for debian and ubuntu, old DB jobs for epel.
	cron := []CronRun{}
	for _, h := range []int{0, 12, 24, 36} {
		e, _ := legacy.ParseCommand("/usr/bin/rsync -avH h::debian /mnt2/debian/")
		cron = append(cron, CronRun{At: at(h, 0), Entry: e})
	}
	ub, _ := legacy.ParseCommand("/root/archive.sh")
	for _, h := range []int{6, 12, 18} { // 18:00 missed by mirrord
		cron = append(cron, CronRun{At: at(h, 0), Entry: ub})
	}
	unk, _ := legacy.ParseCommand("/usr/bin/rsync -a h::x /mnt/unknown/")
	cron = append(cron, CronRun{At: at(3, 0), Entry: unk})

	o := newOldDB(t)
	epel := o.add(oldTask{name: "epel", source: "rsync://ftp.fau.de/epel", dest: "/mnt/epel", flags: `["-a"]`, sched: "30 0,12 * * *", enabled: true})
	o.job(epel, "schedule", "2026-11-01 12:30:00", false)
	o.job(epel, "manual", "2026-11-01 15:00:00", false)   // manual: ignored
	o.job(epel, "schedule", "2026-11-01 20:00:00", true)  // dry run: ignored
	o.job(epel, "schedule", "2026-10-30 12:30:00", false) // outside the window
	tasks, err := legacy.ReadTasks(o.path)
	must(t, err)
	jobs, err := legacy.ReadJobs(o.path, from, to)
	must(t, err)

	res := ShadowReport(ShadowInput{Config: cfg, Shadow: runs, Tasks: tasks, Jobs: jobs, CronRuns: cron, From: from, To: to})
	var b bytes.Buffer
	res.Write(&b)
	golden(t, "testdata/shadow.golden", b.String())

	rows := map[string]ShadowRow{}
	for _, r := range res.Rows {
		rows[r.ID] = r
	}
	if r := rows["debian"]; r.Matched != 4 || len(r.Missed) != 0 || len(r.Extra) != 0 {
		t.Errorf("debian = %+v", r)
	}
	if r := rows["ubuntu"]; r.Matched != 2 || len(r.Missed) != 1 || !r.Missed[0].At.Equal(at(18, 0)) {
		t.Errorf("ubuntu = %+v", r)
	}
	if r := rows["epel"]; r.Matched != 0 || len(r.Missed) != 1 || len(r.Extra) != 1 {
		t.Errorf("epel = %+v", r)
	}
	if len(res.Unmatched) != 1 || res.Decisions != 7 || res.OldRuns != 9 {
		t.Errorf("unmatched %+v decisions %d old %d", res.Unmatched, res.Decisions, res.OldRuns)
	}
	if res.Problems() != 3 {
		t.Errorf("problems = %d", res.Problems())
	}
}

func TestShadowReportWindowEdgesAndTolerance(t *testing.T) {
	cfg := shadowConfig(t)
	for i := range cfg.Mirrors {
		cfg.Mirrors[i].Enabled = true
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	deb, _ := legacy.ParseCommand("/usr/bin/rsync -avH h::debian /mnt2/debian/")
	in := ShadowInput{Config: cfg, From: from, To: to, Tolerance: 10 * time.Minute,
		Shadow: []store.Run{
			{MirrorID: "debian", Trigger: store.TriggerShadow, RequestedBy: "scheduler", QueuedAt: from.Add(2 * time.Minute).Unix()},              // near the start edge, unpaired: not reported
			{MirrorID: "debian", Trigger: store.TriggerShadow, RequestedBy: "scheduler", QueuedAt: from.Add(12*time.Hour + 7*time.Minute).Unix()}, // 7 min after cron: within 10 min
		},
		CronRuns: []CronRun{
			{At: from.Add(12 * time.Hour), Entry: deb},
			{At: to.Add(-5 * time.Minute), Entry: deb}, // near the end edge: not reported
		},
	}
	res := ShadowReport(in)
	for _, r := range res.Rows {
		if r.ID == "debian" && (r.Matched != 1 || len(r.Missed) != 0 || len(r.Extra) != 0) {
			t.Errorf("debian = %+v", r)
		}
	}
	if res.Problems() != 0 {
		t.Errorf("problems = %d", res.Problems())
	}
}
