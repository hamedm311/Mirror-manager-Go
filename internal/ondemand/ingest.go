package ondemand

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Ingest limits.
const (
	// DefaultReadCap bounds the bytes read from one log per pass; the rest
	// is read on the next pass.
	DefaultReadCap = 16 << 20
	// maxPartial bounds a carried-over incomplete line; a longer one is
	// garbage and dropped.
	maxPartial = 64 << 10
)

// EventsLogPath is the fetcher event log under the state dir.
func EventsLogPath(stateDir string) string {
	return filepath.Join(stateDir, "ondemand", fetcher.EventLogName)
}

// AccessLogPath is the nginx access log of one instant mirror.
func AccessLogPath(logDir, id string) string { return filepath.Join(logDir, id+".log") }

// AccessRecord is one parsed od_hitmiss line.
type AccessRecord struct {
	Time   time.Time
	Status int
	Bytes  int64
	Hit    bool // $upstream_addr empty: served by nginx from disk
}

var accessRe = regexp.MustCompile(`^\S+ \S+ \S+ \[([^\]]+)\] "(?:[^"\\]|\\.)*" (\d{3}) (\d+) ` +
	`"(?:[^"\\]|\\.)*" "(?:[^"\\]|\\.)*" ua="([^"]*)" rt=\S+ urt="[^"]*"\s*$`)

// ParseAccessLine parses one od_hitmiss line (other formats are not
// classifiable and return false, as in the old stats.py).
func ParseAccessLine(line []byte) (AccessRecord, bool) {
	m := accessRe.FindSubmatch(line)
	if m == nil {
		return AccessRecord{}, false
	}
	t, err := time.Parse("02/Jan/2006:15:04:05 -0700", string(m[1]))
	if err != nil {
		return AccessRecord{}, false
	}
	st, _ := strconv.Atoi(string(m[2]))
	n, err := strconv.ParseInt(string(m[3]), 10, 64)
	if err != nil {
		return AccessRecord{}, false
	}
	ua := string(m[4])
	return AccessRecord{Time: t.UTC(), Status: st, Bytes: n, Hit: ua == "" || ua == "-"}, true
}

// Ingester reads the logs incrementally into ondemand_stats_hourly.
type Ingester struct {
	Store   *store.Store
	ReadCap int64 // default DefaultReadCap
	// Owners, when not empty, are the only uids a log file may belong to.
	// The agent (root) sets it to the fetch user for the fetcher's event log:
	// that directory is writable by the unprivileged fetcher, so a hard link
	// to a root-only file must not be read. Symlinks are never followed.
	Owners []uint32
}

// deltas aggregates per (mirror, hour).
type deltas map[[2]string]*store.OndemandStats

func (d deltas) at(mirror string, t time.Time) *store.OndemandStats {
	h := store.HourOf(t.Unix())
	k := [2]string{mirror, strconv.FormatInt(h, 10)}
	s := d[k]
	if s == nil {
		s = &store.OndemandStats{MirrorID: mirror, Hour: h}
		d[k] = s
	}
	return s
}

func (d deltas) list() []store.OndemandStats {
	out := make([]store.OndemandStats, 0, len(d))
	for _, s := range d {
		out = append(out, *s)
	}
	return out
}

// IngestAccess adds the new lines of one instant mirror's access log
// (hits, misses, bytes served, status class 2xx..5xx as the old stats.py)
// and returns how many lines were counted.
func (in *Ingester) IngestAccess(ctx context.Context, mirrorID, path string) (int, error) {
	return in.ingest(ctx, path, func(d deltas, line []byte) bool {
		r, ok := ParseAccessLine(line)
		if !ok {
			return false
		}
		s := d.at(mirrorID, r.Time)
		if r.Hit {
			s.Hits++
		} else {
			s.Misses++
		}
		s.BytesServed += r.Bytes
		switch r.Status / 100 {
		case 2:
			s.Status2xx++
		case 3:
			s.Status3xx++
		case 4:
			s.Status4xx++
		case 5:
			s.Status5xx++
		}
		return true
	})
}

var eventMirrorRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// IngestEvents adds the new lines of the fetcher event log with the old
// stats.py semantics: fetch_ok and revalidated (a stale copy replaced by a
// 200 refetch) count successful fetches, bytes and durations; not_modified
// (a 304 revalidation, the old "revalidated" event) counts revalidated;
// fetch_fail / parallel_fail count failures; stale_served has its own
// counter; neg_cache is not counted.
func (in *Ingester) IngestEvents(ctx context.Context, path string) (int, error) {
	return in.ingest(ctx, path, func(d deltas, line []byte) bool {
		var e fetcher.Event
		if json.Unmarshal(line, &e) != nil || !eventMirrorRe.MatchString(e.Mirror) {
			return false
		}
		t, err := time.Parse(time.RFC3339Nano, e.TS)
		if err != nil {
			return false
		}
		s := d.at(e.Mirror, t)
		switch e.Kind {
		case fetcher.KindFetchOK, fetcher.KindRevalidated:
			s.FetchOK++
			s.FetchBytes += max(e.Bytes, 0)
			ms := max(e.MS, 0)
			s.FetchMsSum += ms
			s.FetchMsMax = max(s.FetchMsMax, ms)
		case fetcher.KindNotModified:
			s.Revalidated++
		case fetcher.KindFetchFail, fetcher.KindParallelFail:
			s.FetchFail++
		case fetcher.KindStaleServed:
			s.StaleServed++
		default:
			return false // neg_cache: not counted
		}
		return true
	})
}

// ingest reads what is new in path since its cursor, feeds complete lines
// to count and stores the deltas together with the advanced cursor in one
// transaction (a crash never double-counts or skips a chunk).
//
// The cursor is (inode, offset, partial line). A different inode means the
// file was rotated: the rest of the old file is read first when it is found
// as path.1 (logrotate / the fetcher's own rotation), then the new file from
// 0. A file shorter than the offset was truncated and is read from 0.
func (in *Ingester) ingest(ctx context.Context, path string, count func(deltas, []byte) bool) (int, error) {
	readCap := in.ReadCap
	if readCap <= 0 {
		readCap = DefaultReadCap
	}
	cur, err := in.Store.GetLogCursor(ctx, path)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, err
	}
	found := err == nil
	cur.File = path
	f, ino, size, err := openLog(path, in.Owners)
	if errors.Is(err, fs.ErrNotExist) {
		ino = 0
	} else if err != nil {
		return 0, fmt.Errorf("ingest %s: %w", path, err)
	} else {
		defer f.Close()
	}
	d := deltas{}
	n := 0
	feed := func(lines [][]byte) {
		for _, l := range lines {
			if len(bytes.TrimSpace(l)) > 0 && count(d, l) {
				n++
			}
		}
	}

	if found && cur.Inode != 0 && cur.Inode != ino {
		// Rotated (or gone): finish the old file if it is still around.
		if of, oldIno, oldSize, err := openLog(path+".1", in.Owners); err == nil && oldIno == cur.Inode && oldSize >= cur.Offset {
			data, err := readAt(of, cur.Offset, readCap)
			of.Close()
			if err != nil {
				return 0, fmt.Errorf("ingest %s.1: %w", path, err)
			}
			lines, partial := split(cur.Partial, data)
			cur.Offset += int64(len(data))
			if cur.Offset < oldSize { // cap reached: continue with the old file next time
				cur.Partial = partial
				feed(lines)
				return n, in.Store.IngestOndemand(ctx, cur, d.list())
			}
			feed(append(lines, []byte(partial))) // the last line of a closed file is complete
		} else if err == nil {
			of.Close()
		}
		cur = store.LogCursor{File: path, Inode: ino}
	}
	if ino == 0 { // no current file
		if len(d) == 0 {
			return n, nil
		}
		return n, in.Store.IngestOndemand(ctx, store.LogCursor{File: path}, d.list())
	}
	if !found || cur.Inode == 0 {
		cur.Inode, cur.Offset, cur.Partial = ino, 0, ""
	}
	reset := false
	if size < cur.Offset { // truncated in place
		cur.Offset, cur.Partial, reset = 0, "", true
	}
	if size == cur.Offset && found && len(d) == 0 && !reset {
		return n, nil
	}
	data, err := readAt(f, cur.Offset, readCap)
	if err != nil {
		return 0, fmt.Errorf("ingest %s: %w", path, err)
	}
	lines, partial := split(cur.Partial, data)
	feed(lines)
	cur.Offset += int64(len(data))
	cur.Partial = partial
	return n, in.Store.IngestOndemand(ctx, cur, d.list())
}

// split prepends the carried partial line and splits into complete lines
// plus the new incomplete tail.
func split(partial string, data []byte) ([][]byte, string) {
	buf := append([]byte(partial), data...)
	var lines [][]byte
	for {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, buf[:i])
		buf = buf[i+1:]
	}
	if len(buf) > maxPartial {
		buf = nil
	}
	return lines, string(buf)
}

// openLog opens path for reading without following a symlink (O_NOFOLLOW)
// and checks the opened file itself: a regular file, owned by one of owners
// when that list is not empty. The caller closes the file.
func openLog(path string, owners []uint32) (*os.File, uint64, int64, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, 0, 0, fmt.Errorf("%s is a symlink; refusing to follow it", path)
		}
		return nil, 0, 0, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		f.Close()
		return nil, 0, 0, fmt.Errorf("fstat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		f.Close()
		return nil, 0, 0, fmt.Errorf("%s is not a regular file", path)
	}
	if len(owners) > 0 && !slices.Contains(owners, st.Uid) {
		f.Close()
		return nil, 0, 0, fmt.Errorf("%s is owned by uid %d, want one of %v; refusing to read it", path, st.Uid, owners)
	}
	return f, st.Ino, st.Size, nil
}

func readAt(f *os.File, off, limit int64) ([]byte, error) {
	return io.ReadAll(io.NewSectionReader(f, off, limit))
}
