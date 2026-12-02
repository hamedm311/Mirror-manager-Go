package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func TestMigratePlanExamples(t *testing.T) {
	var out, errb bytes.Buffer
	code := runMigrate([]string{"plan", "-dir", "../../deploy/examples", "-crontab", "../../internal/config/testdata/legacy_crontab.txt"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "22 rows: ") || strings.Contains(out.String(), "UNEXPECTED ") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestMigratePlanUnexpectedFails(t *testing.T) {
	var out, errb bytes.Buffer
	code := runMigrate([]string{"plan", "-dir", "../../internal/migrate/testdata/plan", "-crontab", "../../internal/migrate/testdata/plan/crontab"}, &out, &errb)
	if code != 1 || !strings.Contains(out.String(), "[UNEXPECTED] kali") {
		t.Errorf("exit %d\n%s%s", code, out.String(), errb.String())
	}
}

func TestMigrateUsage(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"bogus"},
		{"plan"}, // needs -old-db or -crontab
		{"plan", "-crontab", "x", "-cron-tz", "Nowhere/Land"},
		{"shadow-report", "-dir", "x"},
		{"shadow-report", "-cron-log", "x", "-from", "2026-01-02T00:00:00Z", "-to", "2026-01-01T00:00:00Z"},
		{"cutover-check", "extra"},
	} {
		var out, errb bytes.Buffer
		if code := runMigrate(args, &out, &errb); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
}

func TestMigrateShadowReport(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "etc")
	must(t, os.MkdirAll(cfgDir, 0o755))
	for _, f := range []string{"mirrord.yaml", "mirrors.yaml"} {
		b, err := os.ReadFile(filepath.Join("../../internal/migrate/testdata/plan", f))
		must(t, err)
		if f == "mirrord.yaml" {
			b = append([]byte("state_dir: "+dir+"\n"), b...)
		}
		must(t, os.WriteFile(filepath.Join(cfgDir, f), b, 0o644))
	}
	st, err := store.Open(filepath.Join(dir, "mirrord.db"), false)
	must(t, err)
	to := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	for _, h := range []int{12, 24, 36} {
		_, err := st.Enqueue(context.Background(), store.NewRun{MirrorID: "debian", Trigger: store.TriggerShadow,
			QueuedAt: to.Add(-48*time.Hour + time.Duration(h)*time.Hour + 7*time.Minute).Unix(), RequestedBy: "scheduler"})
		must(t, err)
	}
	st.Close()
	log := filepath.Join(dir, "cron.log")
	must(t, os.WriteFile(log, []byte(
		"Nov  1 12:00:01 h CRON[1]: (root) CMD (/usr/bin/rsync -avH h::debian /mnt2/debian/)\n"+
			"Nov  2 00:00:01 h CRON[1]: (root) CMD (/usr/bin/rsync -avH h::debian /mnt2/debian/)\n"+
			"Nov  2 12:00:01 h CRON[1]: (root) CMD (/usr/bin/rsync -avH h::debian /mnt2/debian/)\n"), 0o644))

	run := func() (int, string) {
		var out, errb bytes.Buffer
		code := runMigrate([]string{"shadow-report", "-dir", cfgDir, "-cron-log", log, "-to", to.Format(time.RFC3339), "-since", "2d"}, &out, &errb)
		return code, out.String() + errb.String()
	}
	if code, out := run(); code != 0 || !strings.Contains(out, "debian                 OK            3      3       3") {
		t.Errorf("exit %d\n%s", code, out)
	}
	// One more old run mirrord would not have made: exit 1.
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, _ = f.WriteString("Nov  1 18:00:01 h CRON[1]: (root) CMD (/usr/bin/rsync -avH h::debian /mnt2/debian/)\n")
	f.Close()
	if code, out := run(); code != 1 || !strings.Contains(out, "missed  2026-11-01 18:00Z") {
		t.Errorf("exit %d\n%s", code, out)
	}
}

func TestMigrateCutoverCheckInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "mirrord.yaml"), []byte("volumes: []\nbogus: 1\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "mirrors.yaml"), []byte("mirrors: []\n"), 0o644))
	var out, errb bytes.Buffer
	if code := runMigrate([]string{"cutover-check", "-dir", dir, "-crontab", "none"}, &out, &errb); code != 1 ||
		!strings.Contains(out.String(), "FAIL   config") || !strings.Contains(out.String(), "cut-over check: FAIL") {
		t.Errorf("exit %d\n%s%s", code, out.String(), errb.String())
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
