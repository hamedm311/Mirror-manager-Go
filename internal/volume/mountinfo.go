package volume

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Mount is one line of /proc/<pid>/mountinfo.
type Mount struct {
	ID           int
	ParentID     int
	MajMin       string // "8:17"
	Root         string // root of the mount within the filesystem
	MountPoint   string
	Options      string
	FSType       string
	Source       string
	SuperOptions string
}

// ParseMountInfo parses mountinfo text (proc(5)). Escaped characters (\040
// etc.) in paths are decoded. Lines that do not have the expected shape cause
// an error naming the line number.
func ParseMountInfo(r io.Reader) ([]Mount, error) {
	var out []Mount
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		if len(f) < 10 || sep < 0 || len(f) < sep+3 {
			return nil, fmt.Errorf("mountinfo line %d: malformed: %q", n, line)
		}
		id, err1 := strconv.Atoi(f[0])
		parent, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil || !strings.Contains(f[2], ":") {
			return nil, fmt.Errorf("mountinfo line %d: malformed ids: %q", n, line)
		}
		m := Mount{
			ID: id, ParentID: parent, MajMin: f[2],
			Root: unescape(f[3]), MountPoint: unescape(f[4]), Options: f[5],
			FSType: f[sep+1], Source: unescape(f[sep+2]),
		}
		if len(f) > sep+3 {
			m.SuperOptions = f[sep+3]
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	return out, nil
}

// unescape decodes the octal escapes the kernel uses for space, tab, newline
// and backslash in mountinfo fields.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) && isOctal(s[i+1:i+4]) {
			v, _ := strconv.ParseUint(s[i+1:i+4], 8, 8)
			b.WriteByte(byte(v))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if s[i] < '0' || s[i] > '7' {
			return false
		}
	}
	return s[0] <= '3' // fits in a byte
}

// readMountInfo parses the file at path.
func readMountInfo(path string) ([]Mount, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open mountinfo: %w", err)
	}
	defer f.Close()
	ms, err := ParseMountInfo(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return ms, nil
}

// MountAt returns the visible mount whose mount point is exactly path (the
// last one when mounts are stacked).
func MountAt(mounts []Mount, path string) (Mount, bool) {
	var (
		found Mount
		ok    bool
	)
	for _, m := range mounts {
		if m.MountPoint == path {
			found, ok = m, true
		}
	}
	return found, ok
}

// MountOf returns the deepest mount containing path (an absolute, cleaned,
// symlink-free path). Later entries win ties, as they shadow earlier ones.
func MountOf(mounts []Mount, path string) (Mount, bool) {
	var (
		best  Mount
		bestN = -1
	)
	for _, m := range mounts {
		if !within(path, m.MountPoint) {
			continue
		}
		if n := len(m.MountPoint); n >= bestN {
			best, bestN = m, n
		}
	}
	return best, bestN >= 0
}

// within reports whether path equals dir or lies below it (separator-aware).
func within(path, dir string) bool {
	if dir == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == dir || strings.HasPrefix(path, dir+"/")
}
