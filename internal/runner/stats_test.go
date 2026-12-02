package runner

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func p64(v int64) *int64 { return &v }

func eqPtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func fmtPtr(p *int64) string {
	if p == nil {
		return "nil"
	}
	return strconv.FormatInt(*p, 10)
}

func assertStats(t *testing.T, got, want Stats) {
	t.Helper()
	names := []string{"FilesTotal", "FilesCreated", "FilesDeleted", "FilesTransferred", "TotalSize",
		"TransferredSize", "LiteralData", "MatchedData", "BytesSent", "BytesReceived"}
	gf, wf := got.fields(), want.fields()
	for i := range gf {
		if !eqPtr(*gf[i], *wf[i]) {
			t.Errorf("%s = %s, want %s", names[i], fmtPtr(*gf[i]), fmtPtr(*wf[i]))
		}
	}
}

func TestParseStatsFixtures(t *testing.T) {
	tests := []struct {
		file string
		want Stats
	}{
		{"stats_plain.txt", Stats{
			FilesTotal: p64(1234567), FilesCreated: p64(12), FilesDeleted: p64(3), FilesTransferred: p64(45),
			TotalSize: p64(4823456789012), TransferredSize: p64(1234567890), LiteralData: p64(1200000000),
			MatchedData: p64(34567890), BytesSent: p64(1234), BytesReceived: p64(1234567)}},
		{"stats_thousands.txt", Stats{
			FilesTotal: p64(1234567), FilesCreated: p64(0), FilesDeleted: p64(0), FilesTransferred: p64(0),
			TotalSize: p64(4823456789012), TransferredSize: p64(0), LiteralData: p64(0),
			MatchedData: p64(0), BytesSent: p64(1234), BytesReceived: p64(98765432)}},
		{"stats_human.txt", Stats{
			FilesTotal: p64(1234567), FilesCreated: p64(1024), FilesDeleted: p64(7), FilesTransferred: p64(1100),
			TotalSize: p64(4_820_000_000_000), TransferredSize: p64(1_230_000_000), LiteralData: p64(1_200_000_000),
			MatchedData: p64(34_570_000), BytesSent: p64(1230), BytesReceived: p64(1_230_000_000)}},
		{"stats_old.txt", Stats{
			FilesTotal: p64(500), FilesTransferred: p64(2), TotalSize: p64(1000000), TransferredSize: p64(2000),
			LiteralData: p64(2000), MatchedData: p64(0), BytesSent: p64(100), BytesReceived: p64(2500)}},
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			f, err := os.Open(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got := ParseStats(f)
			assertStats(t, got, tc.want)
			if !got.Found() {
				t.Error("Found() = false")
			}
		})
	}
}

func TestParseStatsEdgeCases(t *testing.T) {
	tests := []struct {
		name        string
		in          string
		want        Stats
		found       bool
		wantChanged int64
	}{
		{name: "empty", in: "", found: false},
		{name: "garbage only", in: "rsync: connection unexpectedly closed\n@ERROR: max connections reached\n", found: false},
		{name: "unparsable value keeps others",
			in:    "Number of files: lots\nNumber of deleted files: 4\n",
			want:  Stats{FilesDeleted: p64(4)},
			found: true, wantChanged: 4},
		{name: "partial output cut mid-block",
			in:    "Number of files: 10\nNumber of created files: 2\nNumber of del",
			want:  Stats{FilesTotal: p64(10), FilesCreated: p64(2)},
			found: true, wantChanged: 0}, // created files (dirs, symlinks) are not a change
		{name: "leading whitespace and CR",
			in:    "   Number of regular files transferred: 5\r\n",
			want:  Stats{FilesTransferred: p64(5)},
			found: true, wantChanged: 5},
		{name: "file named like a stats line is not a prefix match",
			in:    "pool/Number of files: 99\n",
			found: false},
		{name: "two blocks: counters summed, totals from last",
			in: "Number of files: 100\nNumber of created files: 1\nNumber of deleted files: 0\n" +
				"Number of regular files transferred: 10\nTotal file size: 1,000 bytes\nTotal bytes received: 500\n" +
				"Number of files: 120\nNumber of created files: 2\nNumber of deleted files: 5\n" +
				"Number of regular files transferred: 3\nTotal file size: 1,200 bytes\nTotal bytes received: 70\n",
			want: Stats{FilesTotal: p64(120), FilesCreated: p64(3), FilesDeleted: p64(5), FilesTransferred: p64(13),
				TotalSize: p64(1200), BytesReceived: p64(570)},
			found: true, wantChanged: 18},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseStats(strings.NewReader(tc.in))
			assertStats(t, got, tc.want)
			if got.Found() != tc.found {
				t.Errorf("Found() = %v, want %v", got.Found(), tc.found)
			}
			if got.Changed() != tc.wantChanged {
				t.Errorf("Changed() = %d, want %d", got.Changed(), tc.wantChanged)
			}
		})
	}
}

func TestStatsParserIncremental(t *testing.T) {
	var p StatsParser
	p.Line("Number of deleted files: 2")
	if s := p.Stats(); !eqPtr(s.FilesDeleted, p64(2)) {
		t.Fatalf("mid-stream Stats: %v", fmtPtr(s.FilesDeleted))
	}
	// Stats() must not consume the open block.
	p.Line("Number of regular files transferred: 1")
	s := p.Stats()
	if !eqPtr(s.FilesDeleted, p64(2)) || !eqPtr(s.FilesTransferred, p64(1)) {
		t.Fatalf("got deleted=%s transferred=%s", fmtPtr(s.FilesDeleted), fmtPtr(s.FilesTransferred))
	}
}

func TestParseNumber(t *testing.T) {
	tests := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"1234", 1234, true},
		{"1,234", 1234, true},
		{"1,234,567,890", 1234567890, true},
		{"1.234.567", 1234567, true},
		{"0.00", 0, true},
		{"2460.40", 2460, true},
		{"2,460.50", 2461, true},
		{"1.23K", 1230, true},
		{"65.54K", 65540, true},
		{"34.57M", 34570000, true},
		{"1.23G", 1230000000, true},
		{"4.82T", 4820000000000, true},
		{"1.5P", 1500000000000000, true},
		{"1,234.56M", 1234560000, true},
		{"12G", 12000000000, true},
		{"1.23GB", 1230000000, true},
		{"9.3E", math.MaxInt64, true},
		{"99E", math.MaxInt64, true},
		{"", 0, false},
		{"G", 0, false},
		{"abc", 0, false},
		{"-5", 0, false},
		{"1.2.3x", 0, false},
		{"12Q", 0, false},
		{"99999999999999999999", 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := ParseNumber(tc.in)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Errorf("ParseNumber(%q) = %d, %v; want %d, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestStatsChangedUnknownIsZero(t *testing.T) {
	if (Stats{}).Changed() != 0 {
		t.Fatal("empty stats changed != 0")
	}
}
