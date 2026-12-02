package runner

import (
	"bufio"
	"io"
	"math"
	"strconv"
	"strings"
)

// Stats holds the numbers rsync prints with --stats. A nil field means the
// line was never seen (or could not be parsed), which callers store as NULL.
//
// When the output holds several --stats blocks (a two-stage script running
// rsync twice), the per-run counters (created, deleted, transferred, bytes,
// literal/matched data) are summed over the blocks while the tree totals
// (FilesTotal, TotalSize) are taken from the last block, which describes the
// final state of the tree.
type Stats struct {
	FilesTotal       *int64 // Number of files
	FilesCreated     *int64 // Number of created files
	FilesDeleted     *int64 // Number of deleted files
	FilesTransferred *int64 // Number of regular files transferred (or "files transferred" on rsync < 3.1)
	TotalSize        *int64 // Total file size (bytes)
	TransferredSize  *int64 // Total transferred file size (bytes)
	LiteralData      *int64 // Literal data (bytes)
	MatchedData      *int64 // Matched data (bytes)
	BytesSent        *int64 // Total bytes sent
	BytesReceived    *int64 // Total bytes received
}

// Found reports whether any stats line was recognised.
func (s Stats) Found() bool {
	for _, p := range s.fields() {
		if *p != nil {
			return true
		}
	}
	return false
}

// Changed returns regular files transferred + files deleted, the contract's
// definition of "the mirror changed" (ARCHITECTURE §4: "transferred+deleted
// > 0 → success"). "Number of created files" is deliberately not counted:
// it includes directories and symlinks, so an empty directory or a recreated
// symlink would otherwise turn a no_change run into success and bump
// last_change_at (the old stats.py SyncStats.changed did count it). Unknown
// counters count as 0.
func (s Stats) Changed() int64 {
	return val(s.FilesDeleted) + val(s.FilesTransferred)
}

func (s *Stats) fields() []**int64 {
	return []**int64{&s.FilesTotal, &s.FilesCreated, &s.FilesDeleted, &s.FilesTransferred,
		&s.TotalSize, &s.TransferredSize, &s.LiteralData, &s.MatchedData, &s.BytesSent, &s.BytesReceived}
}

func val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

type statKey int

const (
	kFilesTotal statKey = iota
	kCreated
	kDeleted
	kTransferred
	kTotalSize
	kTransferredSize
	kLiteral
	kMatched
	kSent
	kReceived
	numKeys
)

// statPrefixes maps the line prefix rsync prints to the key. Both the rsync
// ≥ 3.1 ("regular files transferred") and older ("files transferred")
// spellings are accepted.
var statPrefixes = []struct {
	prefix string
	key    statKey
}{
	{"Number of files:", kFilesTotal},
	{"Number of created files:", kCreated},
	{"Number of deleted files:", kDeleted},
	{"Number of regular files transferred:", kTransferred},
	{"Number of files transferred:", kTransferred},
	{"Total file size:", kTotalSize},
	{"Total transferred file size:", kTransferredSize},
	{"Literal data:", kLiteral},
	{"Matched data:", kMatched},
	{"Total bytes sent:", kSent},
	{"Total bytes received:", kReceived},
}

// summed reports whether a key is accumulated across --stats blocks (true)
// or taken from the last block (false).
func summed(k statKey) bool { return k != kFilesTotal && k != kTotalSize }

// StatsParser consumes output one line at a time and keeps only the parsed
// numbers: memory use is constant regardless of output size. The zero value
// is ready to use.
type StatsParser struct {
	total [numKeys]int64
	has   [numKeys]bool
	block [numKeys]int64
	inBlk [numKeys]bool
}

// Line feeds one output line (without the trailing newline).
func (p *StatsParser) Line(line string) {
	line = strings.TrimSpace(line)
	if line == "" || (line[0] != 'N' && line[0] != 'T' && line[0] != 'L' && line[0] != 'M') {
		return
	}
	for _, sp := range statPrefixes {
		rest, ok := strings.CutPrefix(line, sp.prefix)
		if !ok {
			continue
		}
		n, ok := ParseNumber(firstToken(rest))
		if !ok {
			return // unparsable: keep what we have
		}
		if p.inBlk[sp.key] { // key repeats: a new --stats block started
			p.commit()
		}
		p.block[sp.key], p.inBlk[sp.key] = n, true
		return
	}
}

// commit folds the current block into the totals.
func (p *StatsParser) commit() {
	for k := statKey(0); k < numKeys; k++ {
		if !p.inBlk[k] {
			continue
		}
		if summed(k) && p.has[k] {
			p.total[k] = satAdd(p.total[k], p.block[k])
		} else {
			p.total[k] = p.block[k]
		}
		p.has[k] = true
		p.inBlk[k] = false
	}
}

// Stats returns the numbers seen so far. It does not reset the parser.
func (p *StatsParser) Stats() Stats {
	q := *p
	q.commit()
	var s Stats
	fs := s.fields()
	for k := statKey(0); k < numKeys; k++ {
		if q.has[k] {
			v := q.total[k]
			*fs[k] = &v
		}
	}
	return s
}

// ParseStats parses a complete rsync output. It never fails: unparsable
// lines are ignored and whatever was recognised is returned.
func ParseStats(r io.Reader) Stats {
	var p StatsParser
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), MaxLineBytes)
	for sc.Scan() {
		p.Line(sc.Text())
	}
	return p.Stats()
}

func firstToken(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t("); i >= 0 {
		s = s[:i]
	}
	return s
}

// ParseNumber parses an rsync number as printed with or without -h:
// "1234", "1,234,567", "1.234.567" (period as thousands separator), "0.00",
// and human-readable values with a K/M/G/T/P/E suffix ("1.23G", "4.82T",
// "65.54K", optionally followed by "B"). Suffixes are decimal (K = 1000),
// which is what a single rsync -h prints. Fractions are rounded to the
// nearest integer. ok is false for anything else.
func ParseNumber(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, "B")
	if s == "" {
		return 0, false
	}
	mult := 1.0
	switch s[len(s)-1] {
	case 'K', 'k':
		mult = 1e3
	case 'M':
		mult = 1e6
	case 'G':
		mult = 1e9
	case 'T':
		mult = 1e12
	case 'P':
		mult = 1e15
	case 'E':
		mult = 1e18
	}
	if mult != 1 {
		s = s[:len(s)-1]
	}
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, false
	}
	switch {
	case strings.Contains(s, ","):
		// LC_ALL=C: comma is the thousands separator, period the decimal point.
		s = strings.ReplaceAll(s, ",", "")
	case strings.Count(s, ".") > 1:
		// Locale with period thousands separators: "1.234.567".
		s = strings.ReplaceAll(s, ".", "")
	}
	for _, c := range s {
		if (c < '0' || c > '9') && c != '.' {
			return 0, false
		}
	}
	if mult == 1 && !strings.Contains(s, ".") {
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	f = math.Round(f * mult)
	if f >= math.MaxInt64 {
		return math.MaxInt64, true
	}
	return int64(f), true
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
