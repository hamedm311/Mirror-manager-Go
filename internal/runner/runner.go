package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Limits and defaults.
const (
	// MaxLineBytes caps one log line; the rest of an overlong line is
	// dropped and the line is marked as truncated.
	MaxLineBytes = 64 << 10
	// DefaultStopGrace is the time between SIGTERM and SIGKILL.
	DefaultStopGrace = 30 * time.Second
	// DefaultDrainTimeout is how long the runner waits, after the process
	// group ended, for the output pipe to reach EOF (a process that escaped
	// the group with setsid may still hold it).
	DefaultDrainTimeout = 5 * time.Second
	// DefaultPath is the PATH given to children by DefaultEnv.
	DefaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	tailLines     = 40  // lines kept for the error summary
	tailLineBytes = 512 // bytes kept per tail line
	truncMark     = " …[line truncated by mirrord]"
)

// DefaultEnv is the environment of every child unless Spec.Env is set:
// UTC timestamps (health checks parse rsync --list-only times as UTC), the C
// locale (stable number formats for ParseStats) and a minimal PATH.
func DefaultEnv() []string {
	return []string{"TZ=UTC", "LC_ALL=C", "LANG=C", "PATH=" + DefaultPath, "HOME=/root"}
}

// Spec describes one process to run.
type Spec struct {
	// Argv is the command line; Argv[0] must be an absolute path (no PATH
	// lookup, no shell). Build it with config.Mirror.Argv.
	Argv []string
	// Env is the complete child environment; nil means DefaultEnv().
	Env []string
	// Dir is the working directory; empty means "/".
	Dir string
	// LogPath receives stdout and stderr, line by line. It is created with
	// mode 0640 (parent directories 0750) or appended to if it exists.
	LogPath string
	// Stop, when closed, stops the run (SIGTERM to the process group, then
	// SIGKILL after StopGrace). Nil means "never".
	Stop <-chan struct{}
	// Timeout bounds the whole run; 0 means no limit. Expiry is handled
	// like Stop and reported as TimedOut.
	Timeout time.Duration
	// StopGrace is the SIGTERM → SIGKILL delay; 0 means DefaultStopGrace.
	StopGrace time.Duration
	// DrainTimeout: see DefaultDrainTimeout; 0 means the default.
	DrainTimeout time.Duration
	// OnStart, if set, is called with the child's pid (= its process group
	// id) right after it started, before any output is processed.
	OnStart func(pid int)
	// Logger receives operational messages; nil means slog.Default().
	Logger *slog.Logger
}

// Result describes a finished run.
type Result struct {
	Outcome  Outcome
	ExitCode int    // -1 when the process died from a signal
	Signal   string // signal name when ExitCode == -1
	PID      int

	Stopped  bool // Spec.Stop fired
	TimedOut bool // Spec.Timeout expired
	Canceled bool // the context was cancelled (agent shutdown)
	Killed   bool // SIGKILL had to be sent to the group

	Stats Stats
	// Tail holds the last lines of output (each cut to 512 bytes) for the
	// error summary. It is the only output kept in memory.
	Tail []string

	Started, Finished time.Time
	LogBytes          int64 // bytes written to the log by this run
	TruncatedLines    int   // lines cut at MaxLineBytes
	LogErr            error // first error writing the log (output kept being drained)
}

// Interrupted reports whether the runner ended the process early.
func (r Result) Interrupted() bool { return r.Stopped || r.TimedOut || r.Canceled }

// Duration is Finished - Started.
func (r Result) Duration() time.Duration { return r.Finished.Sub(r.Started) }

// ErrorSummary returns a short text for runs.error: empty for OK outcomes,
// otherwise the reason and the last output lines, at most max bytes.
func (r Result) ErrorSummary(max int) string {
	if r.Outcome.OK() {
		return ""
	}
	var head string
	switch {
	case r.TimedOut:
		head = "timeout"
	case r.Stopped:
		head = "stopped"
	case r.Canceled:
		head = "agent shutdown"
	case r.ExitCode < 0:
		head = "killed by " + r.Signal
	default:
		head = fmt.Sprintf("exit %d", r.ExitCode)
		if m := ExitMeaning(r.ExitCode); m != "" {
			head += " (" + m + ")"
		}
	}
	body := strings.Join(r.Tail, "\n")
	if max <= 0 {
		return head
	}
	s := head
	if body != "" {
		s += "\n" + body
	}
	if len(s) <= max {
		return s
	}
	// Keep the head and the end of the output, the most informative part.
	keep := max - len(head) - len("\n…")
	if keep <= 0 {
		return head[:max]
	}
	return head + "\n…" + validUTF8Suffix(body[len(body)-keep:])
}

// validUTF8Suffix drops leading UTF-8 continuation bytes.
func validUTF8Suffix(s string) string {
	for len(s) > 0 && s[0]&0xC0 == 0x80 {
		s = s[1:]
	}
	return s
}

// Run starts spec.Argv in a new process group, streams its combined output
// into spec.LogPath and waits for it to end. Cancelling ctx stops the run
// like spec.Stop does (and marks it Canceled).
//
// A non-nil error means the process could not be started (bad argv, log
// file, exec failure); a started process always yields a Result with a nil
// error, whatever its exit status.
func Run(ctx context.Context, spec Spec) (Result, error) {
	log := spec.Logger
	if log == nil {
		log = slog.Default()
	}
	if len(spec.Argv) == 0 || !filepath.IsAbs(spec.Argv[0]) {
		return Result{}, fmt.Errorf("runner: argv[0] must be an absolute path, got %q", spec.Argv)
	}
	if spec.LogPath == "" || !filepath.IsAbs(spec.LogPath) {
		return Result{}, fmt.Errorf("runner: log path must be absolute, got %q", spec.LogPath)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("runner: not started: %w", err)
	}
	grace := spec.StopGrace
	if grace <= 0 {
		grace = DefaultStopGrace
	}
	drain := spec.DrainTimeout
	if drain <= 0 {
		drain = DefaultDrainTimeout
	}
	env := spec.Env
	if env == nil {
		env = DefaultEnv()
	}
	dir := spec.Dir
	if dir == "" {
		dir = "/"
	}

	logf, err := openLog(spec.LogPath)
	if err != nil {
		return Result{}, err
	}
	defer logf.Close()
	lw := &logWriter{w: bufio.NewWriterSize(logf, 32<<10)}

	pr, pw, err := os.Pipe()
	if err != nil {
		return Result{}, fmt.Errorf("runner: pipe: %w", err)
	}
	defer pr.Close()

	cmd := &exec.Cmd{
		Path:        spec.Argv[0],
		Args:        spec.Argv,
		Env:         env,
		Dir:         dir,
		Stdout:      pw,
		Stderr:      pw,
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
	}
	res := Result{Started: time.Now()}
	lw.printf("[mirrord] %s start: %s\n", res.Started.UTC().Format(time.RFC3339), quoteArgv(spec.Argv))
	if err := cmd.Start(); err != nil {
		pw.Close()
		lw.printf("[mirrord] start failed: %v\n", err)
		lw.flush()
		return Result{}, fmt.Errorf("runner: start %s: %w", spec.Argv[0], err)
	}
	pw.Close() // the child holds the only write ends now
	res.PID = cmd.Process.Pid
	pgid := res.PID // Setpgid with Pgid 0: the group id is the child's pid
	if spec.OnStart != nil {
		spec.OnStart(res.PID)
	}

	var (
		parser StatsParser
		tail   ring
	)
	readDone := make(chan copyResult, 1)
	go func() { readDone <- copyLines(pr, lw, &parser, &tail) }()
	// waitid(WNOWAIT) reports the leader's exit without reaping it: as a
	// zombie it keeps its pid, so the process group id cannot be reused by
	// an unrelated process while we signal the group below.
	exited := make(chan error, 1)
	go func() { exited <- waitExit(res.PID) }()

	signalGroup := func(sig syscall.Signal) {
		if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			log.Warn("runner: signal process group", "pgid", pgid, "signal", sig.String(), "err", err)
		}
	}

	var timeoutC <-chan time.Time
	if spec.Timeout > 0 {
		t := time.NewTimer(spec.Timeout)
		defer t.Stop()
		timeoutC = t.C
	}
	stopC, ctxDone := spec.Stop, ctx.Done()
	var graceC <-chan time.Time
	interrupt := func(why string) {
		stopC, ctxDone, timeoutC = nil, nil, nil
		log.Info("runner: terminating process group", "pgid", pgid, "reason", why, "grace", grace)
		signalGroup(syscall.SIGTERM)
		gt := time.NewTimer(grace)
		graceC = gt.C
	}
loop:
	for {
		select {
		case err := <-exited:
			if err != nil {
				log.Warn("runner: waitid", "pid", res.PID, "err", err)
			}
			break loop
		case <-stopC:
			res.Stopped = true
			interrupt("stop")
		case <-ctxDone:
			res.Canceled = true
			interrupt("shutdown")
		case <-timeoutC:
			res.TimedOut = true
			interrupt("timeout")
		case <-graceC:
			graceC = nil
			res.Killed = true
			log.Warn("runner: grace expired, killing process group", "pgid", pgid)
			signalGroup(syscall.SIGKILL)
		}
	}
	// Nothing of the group may outlive the run (it would keep writing into
	// the mirror after the locks are released). The leader is still an
	// unreaped zombie here, so -pgid cannot name a foreign group.
	signalGroup(syscall.SIGKILL)

	// Wait for EOF on the pipe. Only a process that left the group (setsid)
	// can still hold it open now; stop reading after the drain timeout.
	var cr copyResult
	select {
	case cr = <-readDone:
	case <-time.After(drain):
		log.Warn("runner: output still open after the process group ended; abandoning it", "pgid", pgid)
		_ = pr.SetReadDeadline(time.Now())
		cr = <-readDone
	}

	if err := cmd.Wait(); err != nil { // reap the leader
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			log.Warn("runner: wait", "pid", res.PID, "err", err)
		}
	}
	res.Finished = time.Now()
	res.ExitCode, res.Signal = exitStatus(cmd)
	res.Stats = parser.Stats()
	res.Tail = tail.lines()
	res.TruncatedLines = cr.truncated
	res.Outcome = Classify(res.ExitCode, res.Interrupted(), res.Stats)

	exitDesc := fmt.Sprintf("exit=%d", res.ExitCode)
	if res.ExitCode < 0 {
		exitDesc = "signal=" + res.Signal
	}
	lw.printf("[mirrord] %s end: %s outcome=%s duration=%s\n",
		res.Finished.UTC().Format(time.RFC3339), exitDesc, res.Outcome, res.Duration().Round(time.Second))
	lw.flush()
	if err := logf.Sync(); err != nil && lw.err == nil {
		lw.err = fmt.Errorf("runner: sync log: %w", err)
	}
	res.LogBytes, res.LogErr = lw.n, lw.err
	if res.LogErr != nil {
		log.Warn("runner: log write failed", "path", spec.LogPath, "err", res.LogErr)
	}
	if cr.err != nil {
		log.Warn("runner: reading output", "err", cr.err)
	}
	return res, nil
}

func openLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("runner: log dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o640)
	if err != nil {
		return nil, fmt.Errorf("runner: open log: %w", err)
	}
	return f, nil
}

// waitExit blocks until pid has exited, leaving it unreaped.
func waitExit(pid int) error {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func exitStatus(cmd *exec.Cmd) (int, string) {
	ps := cmd.ProcessState
	if ps == nil {
		return -1, "unknown"
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return -1, ws.Signal().String()
	}
	return ps.ExitCode(), ""
}

func quoteArgv(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$`") {
			q[i] = fmt.Sprintf("%q", a)
		} else {
			q[i] = a
		}
	}
	return strings.Join(q, " ")
}

// logWriter counts bytes and remembers the first write error; after an
// error it silently drops output so the child is never blocked on a full
// disk.
type logWriter struct {
	w   *bufio.Writer
	n   int64
	err error
}

func (l *logWriter) write(p []byte) {
	if l.err != nil {
		return
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	if err != nil {
		l.err = fmt.Errorf("runner: write log: %w", err)
	}
}

func (l *logWriter) printf(format string, a ...any) { l.write(fmt.Appendf(nil, format, a...)) }

func (l *logWriter) flush() {
	if l.err != nil {
		return
	}
	if err := l.w.Flush(); err != nil {
		l.err = fmt.Errorf("runner: write log: %w", err)
	}
}

type copyResult struct {
	truncated int
	err       error
}

// copyLines streams r into lw line by line. Each line also goes to the
// stats parser and the tail ring. Lines longer than MaxLineBytes are cut.
// The writer is flushed whenever no more input is immediately available,
// so live log tailing sees output promptly without a syscall per line.
func copyLines(r io.Reader, lw *logWriter, p *StatsParser, tail *ring) copyResult {
	br := bufio.NewReaderSize(r, MaxLineBytes)
	var (
		res        copyResult
		discarding bool
	)
	emit := func(line []byte, truncated bool) {
		lw.write(line)
		if truncated {
			lw.write([]byte(truncMark))
		}
		lw.write([]byte{'\n'})
		s := strings.TrimRight(string(line), "\r")
		p.Line(s)
		tail.push(s)
	}
	for {
		frag, err := br.ReadSlice('\n')
		switch {
		case err == nil:
			if discarding {
				discarding = false
			} else {
				emit(frag[:len(frag)-1], false)
			}
		case errors.Is(err, bufio.ErrBufferFull):
			if !discarding {
				emit(frag, true)
				res.truncated++
				discarding = true
			}
		default:
			if len(frag) > 0 && !discarding {
				emit(frag, false)
			}
			lw.flush()
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, os.ErrClosed) {
				res.err = err
			}
			return res
		}
		if br.Buffered() == 0 {
			lw.flush()
		}
	}
}

// ring keeps the last tailLines lines.
type ring struct {
	buf  [tailLines]string
	next int
	full bool
}

func (r *ring) push(s string) {
	if len(s) > tailLineBytes {
		s = s[:tailLineBytes]
	}
	r.buf[r.next] = strings.Clone(s)
	r.next = (r.next + 1) % tailLines
	if r.next == 0 {
		r.full = true
	}
}

func (r *ring) lines() []string {
	if !r.full {
		return append([]string(nil), r.buf[:r.next]...)
	}
	out := make([]string, 0, tailLines)
	out = append(out, r.buf[r.next:]...)
	return append(out, r.buf[:r.next]...)
}
