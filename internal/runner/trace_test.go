package runner

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

func TestTraceContent(t *testing.T) {
	tests := []struct {
		at   time.Time
		want string
	}{
		// `date -u` pads a single-digit day with a space.
		{time.Date(2026, 12, 2, 10, 4, 5, 0, time.UTC), "Wed Dec  2 10:04:05 UTC 2026\n"},
		{time.Date(2026, 11, 22, 23, 0, 0, 0, time.UTC), "Sun Nov 22 23:00:00 UTC 2026\n"},
		// Non-UTC input is converted (Tehran is +03:30).
		{time.Date(2026, 1, 1, 2, 0, 0, 0, time.FixedZone("IRST", 3*3600+1800)), "Wed Dec 31 22:30:00 UTC 2025\n"},
	}
	for _, tc := range tests {
		if got := string(TraceContent(tc.at)); got != tc.want {
			t.Errorf("TraceContent(%v) = %q, want %q", tc.at, got, tc.want)
		}
	}
}

func TestWriteTrace(t *testing.T) {
	old := syscall.Umask(0o077) // the published file must still be 0644
	defer syscall.Umask(old)
	mirror := t.TempDir()
	now := time.Date(2026, 12, 2, 10, 4, 5, 0, time.UTC)
	tr := &config.Trace{File: "project/trace/mirror.hostbaran.com", Hostname: "mirror.hostbaran.com"}
	if err := WriteTrace(mirror, tr, now); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(mirror, tr.File)
	if got := readFile(t, p); got != "Wed Dec  2 10:04:05 UTC 2026\n" {
		t.Errorf("content %q", got)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	// Overwrite atomically; no temp files are left behind.
	if err := WriteTrace(mirror, tr, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, p); !strings.HasPrefix(got, "Wed Dec  2 11:04:05") {
		t.Errorf("not overwritten: %q", got)
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Errorf("trace dir has %d entries, want 1 (temp files left?)", len(ents))
	}
	// Top-level trace file (no directory part) works too.
	if err := WriteTrace(mirror, &config.Trace{File: ".trace"}, now); err != nil {
		t.Fatal(err)
	}
	// Nil trace is a no-op.
	if err := WriteTrace(mirror, nil, now); err != nil {
		t.Fatal(err)
	}
}

func TestWriteTraceRejects(t *testing.T) {
	mirror := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(mirror, "project")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mirror, "isdir", "trace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(mirror, "leaf")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tests := []struct {
		name   string
		mirror string
		file   string
	}{
		{"relative mirror", "mnt/debian", "trace/x"},
		{"absolute file", mirror, "/etc/cron.d/x"},
		{"dotdot", mirror, "../x"},
		{"inner dotdot", mirror, "a/../../x"},
		{"unclean", mirror, "a//b"},
		{"dot", mirror, "."},
		{"symlinked dir escapes the mirror", mirror, "project/trace/x"},
		{"target is a directory", mirror, "isdir/trace"},
		{"missing mirror", filepath.Join(mirror, "nope"), "x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := WriteTrace(tc.mirror, &config.Trace{File: tc.file}, now); err == nil {
				t.Error("expected an error")
			}
		})
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("wrote outside the mirror: %v", ents)
	}
	// A symlink leaf is replaced by the rename, never written through.
	if err := WriteTrace(mirror, &config.Trace{File: "leaf"}, now); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(mirror, "leaf")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("leaf still a symlink: %v %v", fi, err)
	}
}
