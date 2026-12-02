package legacy

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// CronEntry is one sync line of the old root crontab, parsed the way the
// old seed.parse_crontab did (flock wrapper, `&& date -u > TRACE` tail,
// shell scripts ending in .sh, rsync flags/excludes/source/destination).
type CronEntry struct {
	Line      int    // 1-based line number in the file
	Raw       string // the line as written
	Schedule  string // the five cron fields joined by single spaces
	Command   string // the command part of the line
	Commented bool   // the line is commented out ("# 0 */12 * * * rsync …")

	LegacyLock  string // flock -n <lock> -c "…"
	Trace       string // absolute trace file written after a successful run
	Adapter     string // rsync | shell-script
	Script      string
	Flags       []string // rsync flags without --exclude=
	Excludes    []string
	Source      string
	Destination string // trailing "/" stripped, as the old import did
}

// Key is the entry's MatchKey.
func (e CronEntry) Key() string { return MatchKey(e.Adapter, e.Script, e.Destination) }

// Argv is what the old manager would run for this line (import-crontab drops
// --stats from the flags and build_argv appends it again).
func (e CronEntry) Argv() []string {
	if e.Adapter == "shell-script" {
		return []string{"/bin/sh", e.Script}
	}
	flags := make([]string, 0, len(e.Flags))
	for _, f := range e.Flags {
		if !strings.HasPrefix(f, "--stats") {
			flags = append(flags, f)
		}
	}
	return BuildOldArgv(e.Excludes, flags, 0, e.Source, e.Destination)
}

var (
	flockRe     = regexp.MustCompile(`^/?\S*flock\s+-n\s+(\S+)\s+-c\s+(?:'(.+)'|"(.+)")$`)
	dateTraceRe = regexp.MustCompile(`date\s+-u\s*>\s*(\S+)`)
	envLineRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\s*=`)
)

// DefaultCrontabs are the root crontab locations (Debian/Ubuntu, RHEL).
var DefaultCrontabs = []string{"/var/spool/cron/crontabs/root", "/var/spool/cron/root"}

// ReadCrontab parses the crontab file at path.
func ReadCrontab(path string) ([]CronEntry, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	return ParseCrontab(string(b)), nil
}

// FindCrontab returns the first of DefaultCrontabs that exists ("" if none).
func FindCrontab() string {
	for _, p := range DefaultCrontabs {
		if _, err := os.Stat(p); err == nil || !errors.Is(err, os.ErrNotExist) {
			return p
		}
	}
	return ""
}

// ParseCrontab returns the sync lines of a crontab (user crontab format:
// five time fields and the command). Lines that are not rsync commands or
// .sh scripts are ignored. A commented-out line is returned with Commented
// set when what follows the "#" is a valid sync line.
func ParseCrontab(text string) []CronEntry {
	var out []CronEntry
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		commented := false
		if strings.HasPrefix(line, "#") {
			commented = true
			line = strings.TrimSpace(strings.TrimLeft(line, "#"))
		}
		if line == "" || envLineRe.MatchString(line) {
			continue
		}
		var sched, cmd string
		if strings.HasPrefix(line, "@") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			sched, cmd = f[0], strings.TrimSpace(strings.TrimPrefix(line, f[0]))
		} else {
			f := strings.Fields(line)
			if len(f) < 6 {
				continue
			}
			sched = strings.Join(f[:5], " ")
			cmd = line
			for range 5 {
				cmd = strings.TrimSpace(cmd)
				cmd = cmd[strings.IndexAny(cmd, " \t"):]
			}
			cmd = strings.TrimSpace(cmd)
		}
		if commented {
			// Only lines that really are commented-out jobs, not prose.
			if _, err := config.ParseSchedule(sched); err != nil {
				continue
			}
		}
		e, ok := ParseCommand(cmd)
		if !ok {
			continue
		}
		e.Line, e.Raw, e.Schedule, e.Commented = i+1, raw, sched, commented
		out = append(out, e)
	}
	return out
}

// ParseCommand parses the command part of a cron line (also what cron logs
// as "CMD (…)"). It reports false for commands that are not syncs.
func ParseCommand(cmd string) (CronEntry, bool) {
	cmd = strings.TrimSpace(cmd)
	e := CronEntry{Command: cmd}
	if !strings.Contains(cmd, "rsync") && !strings.HasSuffix(cmd, ".sh") {
		return e, false
	}
	if m := flockRe.FindStringSubmatch(cmd); m != nil {
		e.LegacyLock = m[1]
		cmd = m[2]
		if cmd == "" {
			cmd = m[3]
		}
	}
	if i := strings.LastIndex(cmd, "&&"); i >= 0 {
		if tm := dateTraceRe.FindStringSubmatch(cmd[i+2:]); tm != nil {
			e.Trace = tm[1]
		}
		cmd = cmd[:i]
	}
	if c := strings.TrimSpace(cmd); strings.HasSuffix(c, ".sh") {
		e.Adapter, e.Script = "shell-script", c
		return e, true
	}
	toks, err := shellSplit(cmd)
	if err != nil || len(toks) == 0 || !strings.Contains(filepath.Base(toks[0]), "rsync") {
		return e, false
	}
	isFlag := func(t string) bool { return strings.HasPrefix(t, "-") && !isRemote(t) }
	var nonflags []string
	for _, t := range toks[1:] {
		switch {
		case isFlag(t) && strings.HasPrefix(t, "--exclude="):
			e.Excludes = append(e.Excludes, strings.SplitN(t, "=", 2)[1])
		case isFlag(t):
			e.Flags = append(e.Flags, t)
		default:
			nonflags = append(nonflags, t)
		}
	}
	if len(nonflags) < 2 {
		return e, false
	}
	e.Adapter = "rsync"
	e.Source = nonflags[len(nonflags)-2]
	e.Destination = strings.TrimRight(nonflags[len(nonflags)-1], "/")
	return e, true
}

func isRemote(t string) bool { return strings.Contains(t, "::") || strings.HasPrefix(t, "rsync://") }

// shellSplit splits like Python's shlex.split (POSIX mode, no comments):
// single quotes are literal, double quotes allow \\ \" \$ \` escapes, a
// backslash outside quotes escapes the next character.
func shellSplit(s string) ([]string, error) {
	var (
		out   []string
		cur   strings.Builder
		inTok bool
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("unterminated single quote")
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			inTok = true
		case c == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`\n", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("unterminated double quote")
			}
			inTok = true
		case c == '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
			inTok = true
		default:
			cur.WriteByte(c)
			inTok = true
		}
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out, nil
}
