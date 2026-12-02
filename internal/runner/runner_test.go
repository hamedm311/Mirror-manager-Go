package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeScript writes an executable #!/bin/sh script into dir and returns its path.
func fakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeRsync is a stand-in for rsync: it prints a stats fixture and exits with $1.
func fakeRsync(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	return fakeScript(t, dir, "rsync", `
[ -n "$2" ] && cat "$2"
exit "${1:-0}"`)
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func logPath(t *testing.T) string {
	return filepath.Join(t.TempDir(), "logs", "2026", "12", "02", "run-1.log")
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunOutcomes(t *testing.T) {
	rsync := fakeRsync(t)
	nostats := filepath.Join(t.TempDir(), "nostats.txt")
	if err := os.WriteFile(nostats, []byte("hello from a script\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		code     int
		fixture  string
		want     Outcome
		wantExit int
	}{
		{"changed", 0, fixture(t, "stats_plain.txt"), Success, 0},
		{"human changed", 0, fixture(t, "stats_human.txt"), Success, 0},
		{"nothing changed", 0, fixture(t, "stats_thousands.txt"), NoChange, 0},
		{"no stats exit 0 is success", 0, nostats, Success, 0},
		{"vanished files", 24, fixture(t, "stats_plain.txt"), Warn, 24},
		{"partial transfer", 23, fixture(t, "stats_plain.txt"), Failed, 23},
		{"protocol error no stats", 5, nostats, Failed, 5},
		{"syntax error", 1, nostats, Failed, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lp := logPath(t)
			var startedPID int
			res, err := Run(context.Background(), Spec{
				Argv:    []string{rsync, strconv.Itoa(tc.code), tc.fixture},
				LogPath: lp,
				OnStart: func(pid int) { startedPID = pid },
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != tc.want || res.ExitCode != tc.wantExit {
				t.Errorf("outcome=%s exit=%d, want %s exit=%d", res.Outcome, res.ExitCode, tc.want, tc.wantExit)
			}
			if startedPID == 0 || startedPID != res.PID {
				t.Errorf("OnStart pid %d, result pid %d", startedPID, res.PID)
			}
			if res.Interrupted() || res.Killed {
				t.Errorf("unexpected interrupted=%v killed=%v", res.Interrupted(), res.Killed)
			}
			log := readFile(t, lp)
			src := readFile(t, tc.fixture)
			if !strings.Contains(log, src) {
				t.Errorf("log does not contain the child output verbatim:\n%s", log)
			}
			if !strings.Contains(log, "[mirrord]") || !strings.Contains(log, "outcome="+string(tc.want)) {
				t.Errorf("log lacks header/footer:\n%s", log)
			}
			if res.LogBytes != int64(len(log)) {
				t.Errorf("LogBytes=%d, file has %d", res.LogBytes, len(log))
			}
			if tc.want.OK() != (res.ErrorSummary(500) == "") {
				t.Errorf("ErrorSummary=%q for %s", res.ErrorSummary(500), tc.want)
			}
		})
	}
}

func TestRunLogFileModes(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	lp := logPath(t)
	sh := fakeScript(t, t.TempDir(), "s", "echo hi")
	if _, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: lp}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(lp)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("log mode %v, want 0640", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(lp))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o750 {
		t.Errorf("log dir mode %v, want 0750", di.Mode().Perm())
	}
	// A second run appends instead of truncating.
	if _, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: lp}); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(readFile(t, lp), "hi\n"); n != 2 {
		t.Errorf("log has %d runs, want 2 (append)", n)
	}
}

func TestRunEnvironment(t *testing.T) {
	t.Setenv("MIRRORD_LEAK_CHECK", "secret")
	lp := logPath(t)
	sh := fakeScript(t, t.TempDir(), "env", "env; pwd")
	if _, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: lp}); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, lp)
	for _, want := range []string{"TZ=UTC\n", "LC_ALL=C\n", "PATH=" + DefaultPath + "\n", "\n/\n"} {
		if !strings.Contains(log, want) {
			t.Errorf("env output lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "MIRRORD_LEAK_CHECK") {
		t.Error("parent environment leaked into the child")
	}

	// Explicit Env and Dir are used as given.
	lp2 := logPath(t)
	wd := t.TempDir()
	if _, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: lp2, Env: []string{"FOO=bar"}, Dir: wd}); err != nil {
		t.Fatal(err)
	}
	log2 := readFile(t, lp2)
	if !strings.Contains(log2, "FOO=bar") || strings.Contains(log2, "TZ=UTC") || !strings.Contains(log2, wd) {
		t.Errorf("explicit env/dir not applied:\n%s", log2)
	}
}

func TestRunNoShell(t *testing.T) {
	lp := logPath(t)
	sh := fakeScript(t, t.TempDir(), "args", `for a in "$@"; do echo "arg[$a]"; done`)
	evil := "$(touch /nonexistent-mirrord-test); `id` * ; rm -rf x"
	res, err := Run(context.Background(), Spec{Argv: []string{sh, evil, "two words"}, LogPath: lp})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("err=%v exit=%d", err, res.ExitCode)
	}
	log := readFile(t, lp)
	if !strings.Contains(log, "arg["+evil+"]\n") || !strings.Contains(log, "arg[two words]\n") {
		t.Errorf("arguments were not passed verbatim:\n%s", log)
	}
}

func TestRunLongLines(t *testing.T) {
	lp := logPath(t)
	// One 200 KiB line, then a normal stats line which must still be parsed.
	sh := fakeScript(t, t.TempDir(), "long", `
head -c 204800 /dev/zero | tr '\0' 'a'
echo
echo "Number of deleted files: 9"
printf 'no newline at end'`)
	res, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: lp})
	if err != nil {
		t.Fatal(err)
	}
	if res.TruncatedLines != 1 {
		t.Errorf("TruncatedLines=%d, want 1", res.TruncatedLines)
	}
	if !eqPtr(res.Stats.FilesDeleted, p64(9)) {
		t.Errorf("stats after long line: deleted=%s", fmtPtr(res.Stats.FilesDeleted))
	}
	log := readFile(t, lp)
	lines := strings.Split(log, "\n")
	var longest int
	for _, l := range lines {
		longest = max(longest, len(l))
	}
	if longest > MaxLineBytes+len(truncMark) {
		t.Errorf("longest log line %d bytes, cap %d", longest, MaxLineBytes)
	}
	if !strings.Contains(log, truncMark) || !strings.Contains(log, "no newline at end\n") {
		t.Errorf("log missing truncation mark or final partial line")
	}
	for _, l := range res.Tail {
		if len(l) > tailLineBytes {
			t.Errorf("tail line of %d bytes kept", len(l))
		}
	}
}

func TestRunTailBounded(t *testing.T) {
	lp := logPath(t)
	sh := fakeScript(t, t.TempDir(), "many", `i=0; while [ $i -lt 1000 ]; do echo "line $i"; i=$((i+1)); done; exit 11`)
	res, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: lp})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tail) != tailLines || res.Tail[len(res.Tail)-1] != "line 999" || res.Tail[0] != "line 960" {
		t.Errorf("tail = %d lines, first %q last %q", len(res.Tail), res.Tail[0], res.Tail[len(res.Tail)-1])
	}
	if strings.Count(readFile(t, lp), "\nline ") != 1000 {
		t.Error("log does not contain all 1000 lines")
	}
	sum := res.ErrorSummary(200)
	if len(sum) > 200 || !strings.HasPrefix(sum, "exit 11 (error in file I/O)") || !strings.HasSuffix(sum, "line 999") {
		t.Errorf("ErrorSummary(200) = %q", sum)
	}
}

// procGone reports whether pid no longer exists (or is a zombie awaiting
// its reaper, which no longer runs code).
func procGone(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// Format: pid (comm) S ...
	s := string(b)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] == 'Z'
	}
	return false
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if procGone(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("process %d of the group survived", pid)
}

// readPID waits for a pid file written by a fake script.
func readPID(t *testing.T, p string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(p)
		if err == nil && bytes.HasSuffix(b, []byte("\n")) {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err == nil {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid file %s not written", p)
	return 0
}

// groupScript starts a background sleep (a grandchild in the same process
// group), records its pid, then blocks in a foreground sleep.
func groupScript(t *testing.T, prefix string) (script, pidFile string) {
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "child.pid")
	script = fakeScript(t, dir, "group", prefix+`
sleep 300 &
echo $! > `+pidFile+`
echo started
sleep 300`)
	return script, pidFile
}

func TestRunStopKillsWholeGroup(t *testing.T) {
	script, pidFile := groupScript(t, "")
	stop := make(chan struct{})
	done := make(chan Result, 1)
	go func() {
		res, err := Run(context.Background(), Spec{Argv: []string{script}, LogPath: logPath(t), Stop: stop, StopGrace: 5 * time.Second})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	child := readPID(t, pidFile)
	start := time.Now()
	close(stop)
	var res Result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after stop")
	}
	if !res.Stopped || res.Outcome != Interrupted {
		t.Errorf("stopped=%v outcome=%s", res.Stopped, res.Outcome)
	}
	if res.Killed {
		t.Error("SIGTERM should have been enough (no SIGKILL escalation)")
	}
	if time.Since(start) > 4*time.Second {
		t.Errorf("stop took %s", time.Since(start))
	}
	waitGone(t, child)
	if res.ErrorSummary(100) == "" || !strings.HasPrefix(res.ErrorSummary(100), "stopped") {
		t.Errorf("ErrorSummary=%q", res.ErrorSummary(100))
	}
}

func TestRunStopEscalatesToSIGKILL(t *testing.T) {
	// trap '' TERM is inherited by the background sleep (SIG_IGN survives exec).
	script, pidFile := groupScript(t, "trap '' TERM")
	stop := make(chan struct{})
	done := make(chan Result, 1)
	go func() {
		res, _ := Run(context.Background(), Spec{Argv: []string{script}, LogPath: logPath(t), Stop: stop, StopGrace: 200 * time.Millisecond})
		done <- res
	}()
	child := readPID(t, pidFile)
	close(stop)
	var res Result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after SIGKILL escalation")
	}
	if !res.Killed || !res.Stopped || res.Outcome != Interrupted || res.Signal != "killed" {
		t.Errorf("killed=%v stopped=%v outcome=%s signal=%q", res.Killed, res.Stopped, res.Outcome, res.Signal)
	}
	waitGone(t, child)
}

func TestRunTimeout(t *testing.T) {
	script, pidFile := groupScript(t, "")
	res, err := Run(context.Background(), Spec{Argv: []string{script}, LogPath: logPath(t), Timeout: 300 * time.Millisecond, StopGrace: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.Stopped || res.Outcome != Interrupted {
		t.Errorf("timedOut=%v stopped=%v outcome=%s", res.TimedOut, res.Stopped, res.Outcome)
	}
	waitGone(t, readPID(t, pidFile))
	if !strings.HasPrefix(res.ErrorSummary(100), "timeout") {
		t.Errorf("ErrorSummary=%q", res.ErrorSummary(100))
	}
}

func TestRunContextCancel(t *testing.T) {
	script, pidFile := groupScript(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	go func() {
		res, _ := Run(ctx, Spec{Argv: []string{script}, LogPath: logPath(t), StopGrace: 2 * time.Second})
		done <- res
	}()
	child := readPID(t, pidFile)
	cancel()
	res := <-done
	if !res.Canceled || res.Outcome != Interrupted {
		t.Errorf("canceled=%v outcome=%s", res.Canceled, res.Outcome)
	}
	waitGone(t, child)

	// An already cancelled context never starts anything.
	if _, err := Run(ctx, Spec{Argv: []string{script}, LogPath: logPath(t)}); err == nil {
		t.Error("Run with cancelled ctx started a process")
	}
}

func TestRunLeftoverBackgroundProcessKilled(t *testing.T) {
	// The leader exits 0 while a background child still holds the output
	// pipe. Run must not hang and the child must not outlive the run.
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := fakeScript(t, dir, "bg", `
sleep 300 &
echo $! > `+pidFile+`
exit 0`)
	start := time.Now()
	res, err := Run(context.Background(), Spec{Argv: []string{script}, LogPath: logPath(t), DrainTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("Run took %s, background child kept it waiting", time.Since(start))
	}
	if res.ExitCode != 0 || res.Outcome != Success {
		t.Errorf("exit=%d outcome=%s", res.ExitCode, res.Outcome)
	}
	waitGone(t, readPID(t, pidFile))
}

func TestRunEscapedProcessDoesNotHang(t *testing.T) {
	setsid, err := lookPath("setsid")
	if err != nil {
		t.Skip("setsid(1) not installed")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	// The escaped sleep holds the output pipe but is outside the group.
	script := fakeScript(t, dir, "escape", setsid+` sh -c 'echo $$ > `+pidFile+`; exec sleep 300' &
while [ ! -s `+pidFile+` ]; do sleep 0.05; done
exit 0`)
	start := time.Now()
	res, err := Run(context.Background(), Spec{Argv: []string{script}, LogPath: logPath(t), DrainTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	pid := readPID(t, pidFile)
	defer syscall.Kill(pid, syscall.SIGKILL)
	if time.Since(start) > 3*time.Second {
		t.Errorf("Run took %s", time.Since(start))
	}
	if res.Outcome != Success {
		t.Errorf("outcome=%s", res.Outcome)
	}
}

func lookPath(name string) (string, error) {
	for _, d := range strings.Split(DefaultPath, ":") {
		p := filepath.Join(d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}

func TestRunKilledBySignal(t *testing.T) {
	sh := fakeScript(t, t.TempDir(), "selfkill", "echo bye; kill -KILL $$")
	res, err := Run(context.Background(), Spec{Argv: []string{sh}, LogPath: logPath(t)})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != -1 || res.Signal != "killed" || res.Outcome != Interrupted {
		t.Errorf("exit=%d signal=%q outcome=%s", res.ExitCode, res.Signal, res.Outcome)
	}
	if !strings.HasPrefix(res.ErrorSummary(100), "killed by killed") {
		t.Errorf("ErrorSummary=%q", res.ErrorSummary(100))
	}
}

func TestRunSetupErrors(t *testing.T) {
	dir := t.TempDir()
	sh := fakeScript(t, dir, "ok", "exit 0")
	notExec := filepath.Join(dir, "plain")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(filepath.Join(dir, "target.log"), link); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		spec Spec
	}{
		{"empty argv", Spec{LogPath: logPath(t)}},
		{"relative argv0", Spec{Argv: []string{"rsync"}, LogPath: logPath(t)}},
		{"missing binary", Spec{Argv: []string{filepath.Join(dir, "nope")}, LogPath: logPath(t)}},
		{"not executable", Spec{Argv: []string{notExec}, LogPath: logPath(t)}},
		{"relative log", Spec{Argv: []string{sh}, LogPath: "run.log"}},
		{"symlinked log refused", Spec{Argv: []string{sh}, LogPath: link}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Run(context.Background(), tc.spec); err == nil {
				t.Error("expected an error")
			}
		})
	}
	if _, err := os.Lstat(filepath.Join(dir, "target.log")); err == nil {
		t.Error("log written through a symlink")
	}
}

func TestRingTail(t *testing.T) {
	var r ring
	if len(r.lines()) != 0 {
		t.Fatal("empty ring not empty")
	}
	for i := range 3 {
		r.push(strconv.Itoa(i))
	}
	if got := strings.Join(r.lines(), ","); got != "0,1,2" {
		t.Errorf("partial ring = %s", got)
	}
	for i := 3; i < tailLines+5; i++ {
		r.push(strconv.Itoa(i))
	}
	got := r.lines()
	if len(got) != tailLines || got[0] != "5" || got[tailLines-1] != strconv.Itoa(tailLines+4) {
		t.Errorf("full ring = %v", got)
	}
}
