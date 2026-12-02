package health

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseListing(t *testing.T) {
	out := `Welcome to the mirror!
motd line 2024/01/01 00:00:00 not a listing
-rw-r--r--        151,262 2026/12/01 21:33:54 InRelease
lrwxrwxrwx             14 2026/11/30 18:47:01 core.db -> core.db.tar.gz
drwxr-xr-x          4,096 2026/11/02 01:02:03 dists
-rw-r--r--      1.234.567 2026/10/01 00:00:00 big file with spaces.iso
`
	es := ParseListing([]byte(out))
	want := []Entry{
		{'-', 151262, time.Date(2026, 12, 1, 21, 33, 54, 0, time.UTC), "InRelease", ""},
		{'l', 14, time.Date(2026, 11, 30, 18, 47, 1, 0, time.UTC), "core.db", "core.db.tar.gz"},
		{'d', 4096, time.Date(2026, 11, 2, 1, 2, 3, 0, time.UTC), "dists", ""},
		{'-', 1234567, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), "big file with spaces.iso", ""},
	}
	if len(es) != len(want) {
		t.Fatalf("got %d entries: %+v", len(es), es)
	}
	for i := range want {
		if es[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, es[i], want[i])
		}
		if es[i].Mtime.Location() != time.UTC {
			t.Errorf("entry %d not UTC", i)
		}
	}
}

// fakeUpstream answers listings from a map uri → output lines.
type fakeUpstream struct {
	files map[string]string
	calls [][]string
	envs  [][]string
	err   error
}

func (f *fakeUpstream) run(_ context.Context, argv, env []string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	f.envs = append(f.envs, env)
	if f.err != nil {
		return nil, f.err
	}
	uri := argv[len(argv)-1]
	out, ok := f.files[uri]
	if !ok {
		return []byte("rsync: [sender] link_stat failed: No such file or directory (2)\n"), errors.New("exit status 23")
	}
	return []byte(out), nil
}

func TestListerStat(t *testing.T) {
	up := &fakeUpstream{files: map[string]string{
		"rsync://up.example/arch/core/os/x86_64/core.db":        "lrwxrwxrwx 14 2026/11/30 18:47:01 core.db -> core.db.tar.gz\n",
		"rsync://up.example/arch/core/os/x86_64/core.db.tar.gz": "-rw-r--r-- 123,456 2026/12/01 06:00:00 core.db.tar.gz\n",
		"rsync://up.example/arch/dists/a/InRelease":             "-rw-r--r-- 10 2026/12/01 07:00:00 InRelease\n",
		"rsync://up.example/arch/loop":                          "lrwxrwxrwx 4 2026/12/01 07:00:00 loop -> loop\n",
		"rsync://up.example/arch/out":                           "lrwxrwxrwx 4 2026/12/01 07:00:00 out -> ../../etc/passwd\n",
		"rsync://up.example/arch/dir":                           "drwxr-xr-x 4,096 2026/12/01 07:00:00 dir\n",
	}}
	l := Lister{RsyncBin: "/usr/bin/rsync", Run: up.run, Timeout: 5 * time.Second}
	tests := []struct {
		upstream, rel string
		want          time.Time
		wantErr       string
	}{
		{"rsync://up.example/arch/", "core/os/x86_64/core.db", time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC), ""},
		{"rsync://up.example/arch", "dists/a/InRelease", time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC), ""},
		{"rsync://up.example/arch", "loop", time.Time{}, "cannot be followed"},
		{"rsync://up.example/arch", "out", time.Time{}, "outside"},
		{"rsync://up.example/arch", "dir", time.Time{}, "not a regular file"},
		{"rsync://up.example/arch", "missing", time.Time{}, "exit status 23"},
		{"rsync://up.example/arch", "a/*", time.Time{}, "not allowed"},
		{"rsync://up.example/arch", "a/../b", time.Time{}, "not clean"},
		{"https://up.example/arch", "x", time.Time{}, "not rsync://"},
	}
	for _, tc := range tests {
		t.Run(tc.rel, func(t *testing.T) {
			e, err := l.Stat(context.Background(), tc.upstream, tc.rel)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !e.Mtime.Equal(tc.want) {
				t.Errorf("mtime = %s, want %s", e.Mtime, tc.want)
			}
		})
	}
	argv := up.calls[0]
	if argv[0] != "/usr/bin/rsync" || argv[1] != "--list-only" || !slices.Contains(argv, "--timeout=5") {
		t.Errorf("argv = %q", argv)
	}
	if !slices.Contains(up.envs[0], "TZ=UTC") {
		t.Errorf("env = %q", up.envs[0])
	}
}

// TestExecRunnerUTC runs a fake rsync that prints a listing in the zone of
// its TZ variable: the parsed time must be the UTC instant.
func TestExecRunnerUTC(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "rsync")
	script := `#!/bin/sh
for a; do last=$a; done
case "$last" in
  *fail*) echo "@ERROR: unknown module" >&2; exit 5 ;;
esac
printf -- '-rw-r--r--   10 %s InRelease\n' "$(date -d @1764572400 '+%Y/%m/%d %H:%M:%S')"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	l := Lister{RsyncBin: bin}
	e, err := l.Stat(context.Background(), "rsync://up.example/m", "dists/a/InRelease")
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Unix(1764572400, 0).UTC(); !e.Mtime.Equal(want) {
		t.Errorf("mtime = %s, want %s", e.Mtime, want)
	}
	_, err = l.Stat(context.Background(), "rsync://up.example/fail", "x")
	if err == nil || !strings.Contains(err.Error(), "unknown module") {
		t.Errorf("err = %v", err)
	}
}

func TestCheck(t *testing.T) {
	now := base
	root := tree(t, map[string]int{"dists/a/InRelease": 10})
	local := base.Add(-10 * time.Hour).UTC()
	listing := func(t time.Time) string {
		return fmt.Sprintf("-rw-r--r-- 10 %s InRelease\n", t.UTC().Format("2006/01/02 15:04:05"))
	}
	tests := []struct {
		name      string
		preflight error
		upstream  string // listing output; "" = listing fails
		ups       []string
		failures  int
		success   time.Time
		want      State
	}{
		{"in sync", nil, listing(local), []string{"rsync://up/m"}, 0, now.Add(-time.Hour), Healthy},
		{"upstream newer recently", nil, listing(now.Add(-time.Hour)), []string{"rsync://up/m"}, 0, now.Add(-time.Hour), Lagging},
		{"upstream newer long ago", nil, listing(now.Add(-9 * time.Hour)), []string{"rsync://up/m"}, 0, now.Add(-time.Hour), Stale},
		{"listing fails", nil, "", []string{"rsync://up/m"}, 0, now.Add(-time.Hour), Unknown},
		{"no rsync upstream", nil, listing(local), nil, 0, now.Add(-time.Hour), Unknown},
		{"failures", nil, listing(local), []string{"rsync://up/m"}, 3, now.Add(-time.Hour), Stale},
		{"volume broken", errors.New("volume is not mounted"), listing(local), []string{"rsync://up/m"}, 0, now, Broken},
		{"low space is not broken", fmt.Errorf("x: %w", errLowSpace()), listing(local), []string{"rsync://up/m"}, 0, now, Healthy},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			up := &fakeUpstream{files: map[string]string{}}
			if tc.upstream != "" {
				up.files["rsync://up/m/dists/a/InRelease"] = tc.upstream
			}
			c := Checker{
				Preflight: func(_ configVolume, _ string) error { return tc.preflight },
				Lister:    Lister{RsyncBin: "/usr/bin/rsync", Run: up.run},
				Now:       func() time.Time { return now },
			}
			in := testInput(root, tc.ups, tc.failures, tc.success)
			res := c.Check(context.Background(), in)
			if res.State != tc.want {
				t.Errorf("state = %s (%s), want %s", res.State, res.Detail, tc.want)
			}
			if tc.preflight == nil && res.Sentinel != "dists/a/InRelease" {
				t.Errorf("sentinel = %q", res.Sentinel)
			}
		})
	}
}
