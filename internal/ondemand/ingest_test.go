package ondemand

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func accessLine(ts, ua string, status, n int) string {
	return `10.0.0.1 - - [` + ts + `] "GET /pool/a\"b.deb HTTP/1.1" ` + itoa(status) + ` ` + itoa(n) +
		` "-" "apt/2.7 \"x\"" ua="` + ua + `" rt=0.010 urt="0.009"` + "\n"
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestParseAccessLine(t *testing.T) {
	cases := []struct {
		line string
		ok   bool
		want AccessRecord
	}{
		{accessLine("15/Nov/2026:10:20:26 +0330", "", 200, 1234), true,
			AccessRecord{Time: time.Date(2026, 11, 15, 6, 50, 26, 0, time.UTC), Status: 200, Bytes: 1234, Hit: true}},
		{accessLine("15/Nov/2026:10:20:26 +0000", "127.0.0.1:8301", 206, 10), true,
			AccessRecord{Time: time.Date(2026, 11, 15, 10, 20, 26, 0, time.UTC), Status: 206, Bytes: 10, Hit: false}},
		{accessLine("15/Nov/2026:10:20:26 +0000", "-", 404, 0), true,
			AccessRecord{Time: time.Date(2026, 11, 15, 10, 20, 26, 0, time.UTC), Status: 404, Hit: true}},
		{`10.0.0.1 - - [15/Nov/2026:10:20:26 +0000] "GET / HTTP/1.1" 200 5 "-" "curl"`, false, AccessRecord{}}, // combined
		{accessLine("15/Foo/2026:10:20:26 +0000", "", 200, 1), false, AccessRecord{}},
	}
	for i, c := range cases {
		got, ok := ParseAccessLine([]byte(c.line[:len(c.line)-boolInt(c.line[len(c.line)-1] == '\n')]))
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%d: got %+v %v, want %+v %v", i, got, ok, c.want, c.ok)
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func appendFile(t *testing.T, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func totals(t *testing.T, st *store.Store, id string) store.OndemandStats {
	t.Helper()
	rows, err := st.ListOndemandStats(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var s store.OndemandStats
	for _, r := range rows {
		s.Hits += r.Hits
		s.Misses += r.Misses
		s.BytesServed += r.BytesServed
		s.FetchOK += r.FetchOK
		s.FetchFail += r.FetchFail
		s.FetchBytes += r.FetchBytes
		s.FetchMsSum += r.FetchMsSum
		s.FetchMsMax = max(s.FetchMsMax, r.FetchMsMax)
		s.StaleServed += r.StaleServed
		s.Revalidated += r.Revalidated
		s.Status2xx += r.Status2xx
		s.Status3xx += r.Status3xx
		s.Status4xx += r.Status4xx
		s.Status5xx += r.Status5xx
	}
	return s
}

func TestIngestAccessIncremental(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	in := &Ingester{Store: st}
	p := filepath.Join(t.TempDir(), "od.log")
	ts := "15/Nov/2026:10:20:26 +0000"

	// Missing file: nothing, no error.
	if n, err := in.IngestAccess(ctx, "od", p); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	hit, miss := accessLine(ts, "", 200, 100), accessLine(ts, "127.0.0.1:8301", 200, 50)
	appendFile(t, p, hit+miss+hit[:20]) // last line incomplete
	if n, err := in.IngestAccess(ctx, "od", p); err != nil || n != 2 {
		t.Fatalf("first pass %d %v", n, err)
	}
	// Re-run without new data: nothing counted twice.
	if n, _ := in.IngestAccess(ctx, "od", p); n != 0 {
		t.Fatalf("re-run counted %d", n)
	}
	appendFile(t, p, hit[20:]) // completes the partial line
	if n, _ := in.IngestAccess(ctx, "od", p); n != 1 {
		t.Fatalf("partial completion counted %d", n)
	}
	if s := totals(t, st, "od"); s.Hits != 2 || s.Misses != 1 || s.BytesServed != 250 || s.Status2xx != 3 {
		t.Fatalf("totals %+v", s)
	}
	// Rotation: unread lines of the old file (now od.log.1) are read first.
	appendFile(t, p, miss)
	if err := os.Rename(p, p+".1"); err != nil {
		t.Fatal(err)
	}
	appendFile(t, p, hit)
	if n, _ := in.IngestAccess(ctx, "od", p); n != 2 {
		t.Fatalf("rotation counted %d, want 2", n)
	}
	if s := totals(t, st, "od"); s.Hits != 3 || s.Misses != 2 {
		t.Fatalf("after rotation %+v", s)
	}
	// Truncation in place (copytruncate): read from the start again.
	if err := os.Truncate(p, 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := in.IngestAccess(ctx, "od", p); n != 0 {
		t.Fatalf("empty file counted %d", n)
	}
	appendFile(t, p, miss)
	if n, _ := in.IngestAccess(ctx, "od", p); n != 1 {
		t.Fatalf("truncation counted %d", n)
	}
	// Hour bucket is the UTC hour.
	rows, _ := st.ListOndemandStats(ctx, "od", 0)
	if len(rows) != 1 || rows[0].Hour != time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC).Unix() {
		t.Fatalf("buckets %+v", rows)
	}
}

func TestIngestReadCap(t *testing.T) {
	st := openStore(t)
	in := &Ingester{Store: st, ReadCap: 300}
	p := filepath.Join(t.TempDir(), "od.log")
	line := accessLine("15/Nov/2026:10:20:26 +0000", "", 200, 1)
	for range 10 {
		appendFile(t, p, line)
	}
	total := 0
	for range 20 {
		n, err := in.IngestAccess(context.Background(), "od", p)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	if total != 10 {
		t.Fatalf("counted %d lines in capped passes, want 10", total)
	}
}

func TestIngestEvents(t *testing.T) {
	st := openStore(t)
	in := &Ingester{Store: st}
	p := filepath.Join(t.TempDir(), "events.log")
	ev := func(kind string, bytes, ms int64) string {
		b, _ := json.Marshal(fetcher.Event{TS: "2026-11-15T10:20:26.123Z", Mirror: "od", Path: "/a", Kind: kind, Bytes: bytes, MS: ms, Status: 200})
		return string(b) + "\n"
	}
	appendFile(t, p, ev(fetcher.KindFetchOK, 1000, 30)+ev(fetcher.KindFetchOK, 500, 90)+ev(fetcher.KindRevalidated, 10, 5)+
		ev(fetcher.KindFetchFail, 0, 0)+ev(fetcher.KindParallelFail, 0, 0)+ev(fetcher.KindStaleServed, 0, 0)+
		ev(fetcher.KindNotModified, 0, 0)+ev(fetcher.KindNegCache, 0, 0)+"not json\n"+
		`{"ts":"2026-11-15T10:20:26Z","mirror":"../x","kind":"fetch_ok"}`+"\n")
	n, err := in.IngestEvents(context.Background(), p)
	if err != nil || n != 7 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	// Old stats.py semantics: a 200 refetch (revalidated) is a fetch_ok
	// only; a 304 (not_modified) is what "revalidated" counts.
	s := totals(t, st, "od")
	want := store.OndemandStats{FetchOK: 3, FetchFail: 2, FetchBytes: 1510, FetchMsSum: 125, FetchMsMax: 90, StaleServed: 1, Revalidated: 1}
	if s != want {
		t.Fatalf("got %+v\nwant %+v", s, want)
	}
}

func TestIngestAccessStatusClasses(t *testing.T) {
	st := openStore(t)
	in := &Ingester{Store: st}
	p := filepath.Join(t.TempDir(), "od.log")
	ts := "15/Nov/2026:10:20:26 +0000"
	appendFile(t, p, accessLine(ts, "", 200, 1)+accessLine(ts, "", 206, 1)+accessLine(ts, "", 304, 0)+
		accessLine(ts, "127.0.0.1:8301", 404, 0)+accessLine(ts, "127.0.0.1:8301", 410, 0)+accessLine(ts, "127.0.0.1:8301", 502, 0))
	if n, err := in.IngestAccess(context.Background(), "od", p); err != nil || n != 6 {
		t.Fatal(n, err)
	}
	s := totals(t, st, "od")
	if s.Status2xx != 2 || s.Status3xx != 1 || s.Status4xx != 2 || s.Status5xx != 1 {
		t.Fatalf("status classes %+v", s)
	}
}

// The fetcher can write the event log's directory: a symlink or a file of
// another owner put there must never be read by the (root) agent.
func TestIngestRefusesSymlinksAndForeignOwners(t *testing.T) {
	st := openStore(t)
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	appendFile(t, secret, "root-only-secret-without-newline")
	p := filepath.Join(dir, "events.log")
	if err := os.Symlink(secret, p); err != nil {
		t.Fatal(err)
	}
	in := &Ingester{Store: st}
	if _, err := in.IngestEvents(context.Background(), p); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := st.GetLogCursor(context.Background(), p); err == nil {
		t.Fatal("cursor (with the target's bytes) stored for a symlink")
	}
	// Rotated file as a symlink is ignored too.
	os.Remove(p)
	appendFile(t, p, "")
	if err := os.Symlink(secret, p+".1"); err != nil {
		t.Fatal(err)
	}
	if _, err := in.IngestEvents(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	// Owner check: a file not owned by an allowed uid is refused.
	other := &Ingester{Store: st, Owners: []uint32{uint32(os.Getuid()) + 1}}
	if _, err := other.IngestEvents(context.Background(), p); err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Fatalf("foreign owner: %v", err)
	}
	mine := &Ingester{Store: st, Owners: []uint32{uint32(os.Getuid())}}
	if _, err := mine.IngestEvents(context.Background(), p); err != nil {
		t.Fatalf("own file: %v", err)
	}
}
