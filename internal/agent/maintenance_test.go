package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRotateBackups(t *testing.T) {
	dir := t.TempDir()
	names := []string{"mirrord-20260101.db", "mirrord-20260102.db", "mirrord-20260103.db", "mirrord-20251231.db",
		"other.db", "mirrord-2026010.db", "mirrord-20260104.db.tmp", "mirrord-latest.db"}
	for _, n := range names {
		must(t, os.WriteFile(filepath.Join(dir, n), nil, 0o600))
	}
	must(t, os.Mkdir(filepath.Join(dir, "mirrord-20200101.db"), 0o755)) // a directory: never touched
	removed, err := RotateBackups(dir, 2)
	must(t, err)
	if want := []string{"mirrord-20251231.db", "mirrord-20260101.db"}; !slices.Equal(removed, want) {
		t.Errorf("removed %v, want %v", removed, want)
	}
	left, _ := os.ReadDir(dir)
	var got []string
	for _, e := range left {
		got = append(got, e.Name())
	}
	want := []string{"mirrord-20200101.db", "mirrord-2026010.db", "mirrord-20260102.db", "mirrord-20260103.db",
		"mirrord-20260104.db.tmp", "mirrord-latest.db", "other.db"}
	if !slices.Equal(got, want) {
		t.Errorf("left %v, want %v", got, want)
	}
	if r, err := RotateBackups(filepath.Join(dir, "missing"), 2); err != nil || r != nil {
		t.Errorf("missing dir: %v %v", r, err)
	}
}

func TestCleanRunLogs(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"2026/01/01/run-1.log", "2026/01/01/run-2.log", "2026/01/01/notes.txt",
		"2026/03/10/run-3.log", "2026/03/11/run-4.log", "abcd/01/01/run-5.log", "2026/01/xx/run-6.log",
	}
	for _, f := range files {
		p := filepath.Join(root, f)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, nil, 0o640))
	}
	n, err := CleanRunLogs(root, time.Date(2026, 3, 11, 12, 0, 0, 0, time.UTC))
	must(t, err)
	if n != 3 {
		t.Errorf("removed %d, want 3", n)
	}
	for f, exists := range map[string]bool{
		"2026/01/01/run-1.log": false, "2026/01/01/notes.txt": true, "2026/03/10": false,
		"2026/03/11/run-4.log": true, "abcd/01/01/run-5.log": true, "2026/01/xx/run-6.log": true,
	} {
		_, err := os.Stat(filepath.Join(root, f))
		if (err == nil) != exists {
			t.Errorf("%s: exists=%v, want %v", f, err == nil, exists)
		}
	}
	if n, err := CleanRunLogs(filepath.Join(root, "none"), time.Now()); n != 0 || err != nil {
		t.Errorf("missing root: %d %v", n, err)
	}
}

func TestMaintainBackupAndDailyOnce(t *testing.T) {
	e := newEnv(t)
	a := e.newAgent()
	ctx := context.Background()
	// Pin the clock to 03:31 UTC (config timezone is UTC) today.
	n := time.Now().UTC()
	target := time.Date(n.Year(), n.Month(), n.Day(), 3, 31, 0, 0, time.UTC)
	e.offset.Store(int64(target.Sub(time.Now())))
	a.maybeMaintain(ctx)
	bk := filepath.Join(e.p("state/backups"), BackupName(target))
	if _, err := os.Stat(bk); err != nil {
		t.Fatalf("backup: %v", err)
	}
	must(t, os.Remove(bk))
	a.maybeMaintain(ctx) // same day: nothing again
	if _, err := os.Stat(bk); !os.IsNotExist(err) {
		t.Errorf("maintenance ran twice on one day")
	}
	// Before 03:30 the next day: not due.
	e.advance(23*time.Hour + 50*time.Minute) // 03:21 next day
	a.maybeMaintain(ctx)
	next := filepath.Join(e.p("state/backups"), BackupName(target.AddDate(0, 0, 1)))
	if _, err := os.Stat(next); !os.IsNotExist(err) {
		t.Errorf("maintenance ran before 03:30")
	}
	e.advance(10 * time.Minute)
	a.maybeMaintain(ctx)
	if _, err := os.Stat(next); err != nil {
		t.Errorf("next day backup: %v", err)
	}
}

func TestProcessAlive(t *testing.T) {
	self, err := os.Executable()
	must(t, err)
	tests := []struct {
		name  string
		pid   int
		argv0 string
		want  bool
	}{
		{"self no check", os.Getpid(), "", true},
		{"self matching argv0", os.Getpid(), "/some/where/" + filepath.Base(self), true},
		{"self pid reused by other program", os.Getpid(), "/usr/bin/rsync", false},
		{"no pid", 0, "", false},
		{"dead pid", 1 << 22, "", false},
	}
	for _, tc := range tests {
		if got := ProcessAlive(tc.pid, tc.argv0); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}
