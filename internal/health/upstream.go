package health

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Upstream listing limits.
const (
	// DefaultListTimeout bounds one `rsync --list-only` call.
	DefaultListTimeout = 60 * time.Second
	// maxListOutput caps the captured stdout/stderr of one listing.
	maxListOutput = 64 << 10
	// maxLinkHops is how many upstream symlinks are followed.
	maxLinkHops = 3
)

// Runner executes argv (no shell, argv[0] absolute) with exactly env and
// returns its stdout. Tests inject fakes; ExecRunner is the real one.
type Runner func(ctx context.Context, argv, env []string) ([]byte, error)

// ListEnv is the environment of the rsync listing: TZ=UTC makes rsync print
// times in UTC, which ParseListing assumes.
func ListEnv() []string {
	return []string{"TZ=UTC", "LC_ALL=C", "LANG=C", "PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/"}
}

// ExecRunner runs argv in its own process group (killed as a whole on
// cancellation) with bounded output capture.
func ExecRunner(ctx context.Context, argv, env []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty argv")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var out, errb capped
	out.n, errb.n = maxListOutput, 4096
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return out.Bytes(), fmt.Errorf("%w: %s", err, lastLine(msg))
		}
		return out.Bytes(), err
	}
	return out.Bytes(), nil
}

// capped is a bytes.Buffer that silently drops everything beyond n bytes.
type capped struct {
	bytes.Buffer
	n int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.n - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// Entry is one line of `rsync --list-only` output.
type Entry struct {
	Type   byte // '-' file, 'd' dir, 'l' symlink, …
	Size   int64
	Mtime  time.Time // UTC
	Name   string
	Target string // symlink target
}

var listLineRe = regexp.MustCompile(`^([-dlcbps])[rwxsStT-]{9}\s+([0-9][0-9,.]*)\s+(\d{4}/\d{2}/\d{2})\s+(\d{2}:\d{2}:\d{2})\s+(.+)$`)

// ParseListing parses `rsync --list-only` output produced with TZ=UTC.
// Lines that are not listing lines (daemon motd, warnings) are ignored.
func ParseListing(out []byte) []Entry {
	var es []Entry
	for _, line := range strings.Split(string(out), "\n") {
		m := listLineRe.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		t, err := time.ParseInLocation("2006/01/02 15:04:05", m[3]+" "+m[4], time.UTC)
		if err != nil {
			continue
		}
		size, err := strconv.ParseInt(strings.NewReplacer(",", "", ".", "").Replace(m[2]), 10, 64)
		if err != nil {
			size = -1
		}
		e := Entry{Type: m[1][0], Size: size, Mtime: t, Name: m[5]}
		if e.Type == 'l' {
			if name, target, ok := strings.Cut(e.Name, " -> "); ok {
				e.Name, e.Target = name, target
			}
		}
		es = append(es, e)
	}
	return es
}

var safeRelRe = regexp.MustCompile(`^[A-Za-z0-9._+~@=,-]+(/[A-Za-z0-9._+~@=,-]+)*$`)

// checkRel refuses paths the rsync daemon would glob-expand or that leave
// the module.
func checkRel(rel string) error {
	if !safeRelRe.MatchString(rel) {
		return fmt.Errorf("path %q has characters not allowed in an upstream listing", rel)
	}
	for _, c := range strings.Split(rel, "/") {
		if c == "." || c == ".." {
			return fmt.Errorf("path %q is not clean", rel)
		}
	}
	return nil
}

// Lister lists single files on an rsync upstream.
type Lister struct {
	RsyncBin string        // absolute path of rsync
	Run      Runner        // default ExecRunner
	Timeout  time.Duration // per call, default DefaultListTimeout
}

// Stat returns the mtime of upstream/rel, following up to 3 symlinks
// (relative targets that stay inside the module).
func (l Lister) Stat(ctx context.Context, upstream, rel string) (Entry, error) {
	if !strings.HasPrefix(upstream, "rsync://") {
		return Entry{}, fmt.Errorf("upstream %q is not rsync://", upstream)
	}
	for hop := 0; ; hop++ {
		e, err := l.list(ctx, upstream, rel)
		if err != nil {
			return Entry{}, err
		}
		if e.Type != 'l' {
			if e.Type != '-' {
				return Entry{}, fmt.Errorf("upstream %s is not a regular file (type %c)", rel, e.Type)
			}
			return e, nil
		}
		if hop >= maxLinkHops || e.Target == "" || strings.HasPrefix(e.Target, "/") {
			return Entry{}, fmt.Errorf("upstream %s is a symlink to %q that cannot be followed", rel, e.Target)
		}
		next := path.Clean(path.Join(path.Dir(rel), e.Target))
		if next == ".." || strings.HasPrefix(next, "../") {
			return Entry{}, fmt.Errorf("upstream %s links outside the module (%s)", rel, e.Target)
		}
		rel = next
	}
}

func (l Lister) list(ctx context.Context, upstream, rel string) (Entry, error) {
	if err := checkRel(rel); err != nil {
		return Entry{}, err
	}
	timeout := l.Timeout
	if timeout <= 0 {
		timeout = DefaultListTimeout
	}
	run := l.Run
	if run == nil {
		run = ExecRunner
	}
	secs := strconv.Itoa(max(1, int(timeout/time.Second)))
	uri := strings.TrimRight(upstream, "/") + "/" + rel
	argv := []string{l.RsyncBin, "--list-only", "--no-motd", "--timeout=" + secs, "--contimeout=" + secs, uri}
	cctx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	out, err := run(cctx, argv, ListEnv())
	if err != nil {
		return Entry{}, fmt.Errorf("rsync --list-only %s: %w", uri, err)
	}
	es := ParseListing(out)
	base := path.Base(rel)
	for _, e := range es {
		if e.Name == base || e.Name == rel {
			return e, nil
		}
	}
	if len(es) == 1 && es[0].Type != 'd' {
		return es[0], nil
	}
	return Entry{}, fmt.Errorf("rsync --list-only %s: file not in listing", uri)
}
