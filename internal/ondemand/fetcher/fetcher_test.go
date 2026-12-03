package fetcher

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

var modTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func TestMissThenHit(t *testing.T) {
	var gotPath atomic.Value
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.EscapedPath())
		if ua := r.Header.Get("User-Agent"); ua != UserAgent {
			t.Errorf("User-Agent %q", ua)
		}
		if ae := r.Header.Get("Accept-Encoding"); ae != "" {
			t.Errorf("Accept-Encoding %q sent; stored bytes must be the origin file", ae)
		}
		http.ServeContent(w, r, "", modTime, strings.NewReader("payload:"+r.URL.Path))
	})
	h := newHarness(t, o, nil)

	rel := "pool/main/ü b.deb"
	reqPath := "/pool//main/" + "%C3%BC%20b.deb"
	rec := h.do(http.MethodGet, reqPath)
	wantAccel(t, rec, "/__od-static/od/pool/main/%C3%BC%20b.deb")
	if got := gotPath.Load(); got != "/base/pool/main/%C3%BC%20b.deb" {
		t.Fatalf("origin saw %q", got)
	}
	if got := h.read(rel); got != "payload:/base/"+rel {
		t.Fatalf("stored %q", got)
	}
	fi, _ := os.Stat(filepath.Join(h.root, rel))
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode())
	}
	wantAccel(t, h.do(http.MethodGet, "/"+EscapePath(rel)), "/__od-static/od/pool/main/%C3%BC%20b.deb")
	if n := o.hits.Load(); n != 1 {
		t.Fatalf("origin hits %d, want 1", n)
	}
	if k := h.eventKinds(); !slices.Equal(k, []string{KindFetchOK}) {
		t.Fatalf("events %v", k)
	}
	if h.f.flights.size() != 0 {
		t.Fatal("single-flight entries leaked")
	}
}

func TestRequestRouting(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/a": "a"}, modTime))
	h := newHarness(t, o, nil)
	disabled := odFor(o, t.TempDir())
	disabled.ID, disabled.Enabled = "off", false
	if err := h.f.Reload([]config.OnDemand{odFor(o, h.root), disabled}); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, method, mirror, path string
		code                       int
	}{
		{"no header", http.MethodGet, "", "/a", 404},
		{"unknown mirror", http.MethodGet, "nope", "/a", 404},
		{"disabled mirror", http.MethodGet, "off", "/a", 404},
		{"post", http.MethodPost, "od", "/a", 405},
		{"static probe", http.MethodGet, "od", "/__od-static/od/a", 404},
		{"root", http.MethodGet, "od", "/", 400},
		{"dir", http.MethodGet, "od", "/a/", 400},
		{"traversal", http.MethodGet, "od", "/x/../../etc/passwd", 400},
		{"encoded traversal", http.MethodGet, "od", "/%2e%2e/etc/passwd", 400},
		{"temp", http.MethodGet, "od", "/.od-tmp-1.part", 400},
		{"head traversal", http.MethodHead, "od", "/../a", 400},
		{"nul", http.MethodGet, "od", "/a%00b", 400},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wantStatus(t, h.doMirror(tc.method, tc.mirror, tc.path), tc.code)
		})
	}
	if n := o.hits.Load(); n != 0 {
		t.Fatalf("origin contacted %d times", n)
	}
	h.assertEmptyRoot()
}

func TestTruncatedDownloadStoresNothing(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		w.WriteHeader(200)
		w.Write(bytes.Repeat([]byte("x"), 5000))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // connection dropped mid-body
	})
	h := newHarness(t, o, nil)
	wantStatus(t, h.do(http.MethodGet, "/deep/dir/file.iso"), http.StatusBadGateway)
	h.assertEmptyRoot()
	if k := h.eventKinds(); !slices.Equal(k, []string{KindFetchFail}) {
		t.Fatalf("events %v", k)
	}
}

func TestStreamCopyCountsBytes(t *testing.T) {
	f := &Fetcher{opts: Options{IdleReadTimeout: time.Minute}}
	u := &usage{}
	tests := []struct {
		name    string
		body    string
		cl, max int64
		budget  int64
		wantErr error
	}{
		{"exact", "12345", 5, 100, 0, nil},
		{"short", "123", 5, 100, 0, errTruncated},
		{"long", "1234567", 5, 100, 0, errTruncated},
		{"unknown length", "1234567", -1, 100, 0, nil},
		{"too large", "1234567", -1, 4, 0, errTooLarge},
		{"chunked over budget", "1234567", -1, 100, 3, errBudget},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u.setScanned(0)
			res := u.reserve(tc.budget, 0)
			var dst bytes.Buffer
			_, err := f.streamCopy(t.Context(), func() {}, strings.NewReader(tc.body), &dst, tc.cl, tc.max, res)
			if tc.wantErr == nil && err != nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err %v, want %v", err, tc.wantErr)
			}
			res.release()
			if u.get() != 0 {
				t.Fatalf("released reservation left %d bytes", u.get())
			}
		})
	}
}

func TestSingleFlight(t *testing.T) {
	gate := make(chan struct{})
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		<-gate
		io.WriteString(w, "content")
	})
	h := newHarness(t, o, nil)
	const n = 20
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = h.do(http.MethodGet, "/same/file").Code
		}()
	}
	time.Sleep(200 * time.Millisecond) // let all requests queue on the path lock
	close(gate)
	wg.Wait()
	for i, c := range codes {
		if c != 200 {
			t.Fatalf("request %d: %d", i, c)
		}
	}
	if got := o.hits.Load(); got != 1 {
		t.Fatalf("origin hits %d, want 1", got)
	}
	if h.f.flights.size() != 0 {
		t.Fatal("single-flight entries leaked")
	}
}

func TestTTLRevalidation(t *testing.T) {
	const rel = "repo/repomd.xml"
	tests := []struct {
		name     string
		age      time.Duration
		origin   http.HandlerFunc
		dns      bool // origin host does not resolve
		code     int
		content  string // expected file content afterwards
		kind     string
		touched  bool
		contacts int64
	}{
		{name: "fresh", age: 10 * time.Minute, code: 200, content: "old", contacts: 0},
		{name: "304 touches mtime", age: 2 * time.Hour, code: 200, content: "old", kind: KindNotModified, touched: true, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("If-Modified-Since") == "" {
					t.Error("no If-Modified-Since")
				}
				w.WriteHeader(http.StatusNotModified)
			}},
		{name: "200 replaces", age: 2 * time.Hour, code: 200, content: "new", kind: KindRevalidated, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "new") }},
		{name: "5xx in grace serves stale", age: 2 * time.Hour, code: 200, content: "old", kind: KindStaleServed, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }},
		{name: "5xx beyond grace", age: 30 * time.Hour, code: 502, content: "old", kind: KindFetchFail, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }},
		{name: "truncated in grace serves stale", age: 2 * time.Hour, code: 200, content: "old", kind: KindStaleServed, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "50")
				io.WriteString(w, "partial")
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}},
		{name: "404 is not served stale", age: 2 * time.Hour, code: 404, content: "old", kind: KindFetchFail, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }},
		{name: "DNS failure in grace serves stale", age: 2 * time.Hour, dns: true, code: 200, content: "old", kind: KindStaleServed},
		{name: "DNS failure beyond grace", age: 30 * time.Hour, dns: true, code: 504, content: "old", kind: KindFetchFail},
		{name: "410 is not served stale", age: 2 * time.Hour, code: 410, content: "old", kind: KindFetchFail, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusGone) }},
		{name: "401 is not served stale", age: 2 * time.Hour, code: 401, content: "old", kind: KindFetchFail, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }},
		{name: "blocked redirect is not served stale", age: 2 * time.Hour, code: 502, content: "old", kind: KindFetchFail, contacts: 1,
			origin: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://elsewhere.example.net/x", http.StatusFound)
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := newOrigin(t, tc.origin)
			h := newHarness(t, o, func(od *config.OnDemand, opts *Options) {
				od.TTL.Duration = time.Hour
				od.StaleGrace.Duration = 3 * time.Hour
				if tc.dns {
					od.Origin = strings.Replace(o.URL, "127.0.0.1", "origin.example.com", 1) + "/base"
					opts.Lookup = lookupTo("origin.example.com")
				}
			})
			p := filepath.Join(h.root, rel)
			writeFile(t, p, "old")
			setAge(t, p, tc.age)
			before, _ := os.Stat(p)
			rec := h.do(http.MethodGet, "/"+rel)
			if tc.code == 200 {
				wantAccel(t, rec, "/__od-static/od/"+rel)
			} else {
				wantStatus(t, rec, tc.code)
			}
			if got := h.read(rel); got != tc.content {
				t.Fatalf("content %q, want %q", got, tc.content)
			}
			after, _ := os.Stat(p)
			if touched := time.Since(after.ModTime()) < time.Minute; touched != (tc.touched || tc.kind == KindRevalidated) {
				t.Fatalf("mtime before %v after %v", before.ModTime(), after.ModTime())
			}
			if got := o.hits.Load(); got != tc.contacts {
				t.Fatalf("origin hits %d, want %d", got, tc.contacts)
			}
			kinds := h.eventKinds()
			if tc.kind == "" && len(kinds) != 0 || tc.kind != "" && !slices.Equal(kinds, []string{tc.kind}) {
				t.Fatalf("events %v, want %q", kinds, tc.kind)
			}
			entries, _ := os.ReadDir(filepath.Dir(p))
			if len(entries) != 1 {
				t.Fatalf("leftover files: %v", entries)
			}
		})
	}
}

func TestIfModifiedSinceIsFileMtime(t *testing.T) {
	var ims atomic.Value
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		ims.Store(r.Header.Get("If-Modified-Since"))
		w.WriteHeader(304)
	})
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) { od.TTL.Duration = time.Minute })
	p := filepath.Join(h.root, "f")
	writeFile(t, p, "x")
	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	wantAccel(t, h.do(http.MethodGet, "/f"), "/__od-static/od/f")
	if got := ims.Load(); got != "Fri, 02 Jan 2026 03:04:05 GMT" {
		t.Fatalf("If-Modified-Since %q", got)
	}
}

func TestSizeLimits(t *testing.T) {
	big := strings.Repeat("z", 300<<10) // 300 KiB
	withCL := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(big)))
		io.WriteString(w, big)
	}
	chunked := func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < len(big); i += 32 << 10 {
			io.WriteString(w, big[i:min(len(big), i+32<<10)])
			w.(http.Flusher).Flush()
		}
	}
	tests := []struct {
		name      string
		h         http.HandlerFunc
		maxFileMB int
		cacheMB   int
		preload   int // bytes already cached
		code      int
	}{
		{"413 by Content-Length", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(2<<20))
			w.WriteHeader(200)
		}, 1, 0, 0, 413},
		{"413 while streaming chunked", func(w http.ResponseWriter, r *http.Request) {
			for range 40 {
				w.Write(make([]byte, 64<<10))
				w.(http.Flusher).Flush()
			}
		}, 1, 0, 0, 413},
		{"507 by Content-Length", withCL, 64, 1, 900 << 10, 507},
		{"507 while streaming chunked", chunked, 64, 1, 900 << 10, 507},
		{"fits budget with Content-Length", withCL, 64, 1, 500 << 10, 200},
		{"fits budget chunked", chunked, 64, 1, 500 << 10, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := newOrigin(t, tc.h)
			root := t.TempDir()
			if tc.preload > 0 {
				writeFile(t, filepath.Join(root, "old", "pre.bin"), strings.Repeat("p", tc.preload))
				writeFile(t, filepath.Join(root, "old", TempPrefix+"x.part"), strings.Repeat("t", 1<<20)) // not counted
			}
			h := newHarness(t, o, func(od *config.OnDemand, _ *Options) {
				od.Root = root
				od.MaxFileMB, od.MaxCacheMB = tc.maxFileMB, tc.cacheMB
			})
			h.root = root
			if tc.cacheMB > 0 && h.f.CacheBytes("od") != int64(tc.preload) {
				t.Fatalf("scanned %d bytes, want %d", h.f.CacheBytes("od"), tc.preload)
			}
			rec := h.do(http.MethodGet, "/new/dir/file.bin")
			_, statErr := os.Stat(filepath.Join(root, "new"))
			if tc.code == 200 {
				wantAccel(t, rec, "/__od-static/od/new/dir/file.bin")
				if h.read("new/dir/file.bin") != big {
					t.Fatal("content mismatch")
				}
				if got, want := h.f.CacheBytes("od"), int64(tc.preload+len(big)); got != want {
					t.Fatalf("usage %d, want %d", got, want)
				}
				return
			}
			wantStatus(t, rec, tc.code)
			if statErr == nil {
				t.Fatal("failed download left files or directories behind")
			}
			if tc.cacheMB > 0 && h.f.CacheBytes("od") != int64(tc.preload) {
				t.Fatalf("usage %d after failure, want %d", h.f.CacheBytes("od"), tc.preload)
			}
		})
	}
}

func TestBudgetReplacementNeedsOnlyGrowth(t *testing.T) {
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, strings.Repeat("n", 600<<10)) })
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) {
		od.MaxCacheMB = 1
		od.TTL.Duration = time.Minute
	})
	p := filepath.Join(h.root, "f")
	writeFile(t, p, strings.Repeat("o", 500<<10))
	setAge(t, p, time.Hour)
	if err := h.f.Reload([]config.OnDemand{h.f.mirror("od").cfg}); err != nil {
		t.Fatal(err)
	}
	// Cache is "full" with 500K + 400K elsewhere; replacing 500K by 600K fits 1M.
	writeFile(t, filepath.Join(h.root, "other"), strings.Repeat("x", 400<<10))
	h.f.mirror("od").usage.setScanned(900 << 10)
	wantAccel(t, h.do(http.MethodGet, "/f"), "/__od-static/od/f")
	if got := h.f.CacheBytes("od"); got != 1000<<10 {
		t.Fatalf("usage %d, want %d", got, 1000<<10)
	}
}

func TestRedirects(t *testing.T) {
	target := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "landed") })
	targetURL := strings.Replace(target.URL, "127.0.0.1", "example.com", 1)
	tests := []struct {
		name     string
		location string
		allow    []string
		code     int
		landed   int64
	}{
		{"same host", "", nil, 200, 0},
		{"allowed redirect host", targetURL + "/x", []string{"example.com"}, 200, 1},
		{"disallowed host", targetURL + "/x", nil, 502, 0},
		{"plain http", "http://127.0.0.1:1/x", nil, 502, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var o *origin
			o = newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/final" {
					io.WriteString(w, "same-host")
					return
				}
				loc := tc.location
				if loc == "" {
					loc = o.URL + "/final"
				}
				http.Redirect(w, r, loc, http.StatusFound)
			})
			h := newHarness(t, o, func(od *config.OnDemand, opts *Options) {
				od.RedirectHosts = tc.allow
				opts.Lookup = lookupTo()
				opts.RootCAs.AddCert(target.Certificate()) // trust both servers
			})
			before := target.hits.Load()
			rec := h.do(http.MethodGet, "/file")
			wantStatus(t, rec, tc.code)
			if got := target.hits.Load() - before; got != tc.landed {
				t.Fatalf("redirect target hits %d, want %d", got, tc.landed)
			}
			if tc.code != 200 {
				h.assertEmptyRoot()
			}
		})
	}
}

func TestTooManyRedirects(t *testing.T) {
	var o *origin
	o = newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/r"))
		http.Redirect(w, r, fmt.Sprintf("%s/r%d", o.URL, n+1), http.StatusFound)
	})
	h := newHarness(t, o, nil)
	wantStatus(t, h.do(http.MethodGet, "/file"), 502)
	if got := o.hits.Load(); got != 6 { // original + 5 allowed redirects
		t.Fatalf("origin hits %d, want 6", got)
	}
}

func TestPrivateOriginBlockedByDialer(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow_private=%v", allow), func(t *testing.T) {
			o := newOrigin(t, files(map[string]string{"/base/f": "data"}, modTime))
			h := newHarness(t, o, func(od *config.OnDemand, opts *Options) {
				od.AllowPrivateOrigin = allow
				// A public-looking name that resolves to loopback (DNS rebinding).
				od.Origin = strings.Replace(o.URL, "127.0.0.1", "example.com", 1) + "/base"
				opts.Lookup = lookupTo()
			})
			rec := h.do(http.MethodGet, "/f")
			head := h.do(http.MethodHead, "/g")
			if !allow {
				wantStatus(t, rec, 502)
				wantStatus(t, head, 502)
				if o.hits.Load() != 0 {
					t.Fatal("connection to a loopback origin was made")
				}
				h.assertEmptyRoot()
				return
			}
			wantAccel(t, rec, "/__od-static/od/f")
		})
	}
}

func TestForbiddenIP(t *testing.T) {
	tests := map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "172.16.0.1": true, "192.168.1.1": true,
		"169.254.169.254": true, "100.64.0.1": true, "100.127.255.255": true, "0.0.0.0": true,
		"224.0.0.1": true, "255.255.255.255": true, "::1": true, "::": true, "fe80::1": true,
		"fc00::1": true, "ff02::1": true, "::ffff:127.0.0.1": true, "64:ff9b::a00:1": true,
		"8.8.8.8": false, "1.1.1.1": false, "100.128.0.1": false, "2606:4700::1111": false,
		"64:ff9b::808:808": false,
	}
	for s, want := range tests {
		if got := forbiddenIP(mustAddr(t, s)); got != want {
			t.Errorf("forbiddenIP(%s) = %v, want %v", s, got, want)
		}
	}
}

// rangeOrigin serves data with ranges; bad, when set, corrupts range answers.
func rangeOrigin(t *testing.T, data []byte, etag string, bad func(w http.ResponseWriter, r *http.Request) bool) (*origin, *atomic.Int64, *atomic.Int64) {
	var ranged, ifRange atomic.Int64
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			ranged.Add(1)
			if r.Header.Get("If-Range") == etag {
				ifRange.Add(1)
			}
			if bad != nil && bad(w, r) {
				return
			}
		}
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "", modTime, bytes.NewReader(data))
	})
	return o, &ranged, &ifRange
}

func TestParallelDownload(t *testing.T) {
	data := make([]byte, 3<<20+12345)
	rand.Read(data)
	o, ranged, ifRange := rangeOrigin(t, data, `"v1"`, nil)
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) {
		od.FetchConnections, od.ParallelMinMB = 4, 1
	})
	wantAccel(t, h.do(http.MethodGet, "/iso/big.iso"), "/__od-static/od/iso/big.iso")
	if !bytes.Equal([]byte(h.read("iso/big.iso")), data) {
		t.Fatal("assembled file differs from origin")
	}
	if ranged.Load() != 4 || ifRange.Load() != 4 {
		t.Fatalf("ranged requests %d (If-Range %d), want 4", ranged.Load(), ifRange.Load())
	}
}

func TestParallelDownloadFailures(t *testing.T) {
	data := make([]byte, 2<<20)
	rand.Read(data)
	tests := []struct {
		name string
		bad  func(w http.ResponseWriter, r *http.Request) bool
	}{
		{"wrong Content-Range", func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				return false
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 1-%d/%d", len(data)/2, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[1 : len(data)/2+1])
			return true
		}},
		{"range ignored (file changed)", func(w http.ResponseWriter, r *http.Request) bool {
			w.Write(data)
			return true
		}},
		{"short segment", func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)/2-1, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(len(data)/2))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(data[:100])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
			return false
		}},
		{"segment 500", func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				w.WriteHeader(500)
				return true
			}
			return false
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, _, _ := rangeOrigin(t, data, `"v1"`, tc.bad)
			h := newHarness(t, o, func(od *config.OnDemand, _ *Options) {
				od.FetchConnections, od.ParallelMinMB = 2, 1
			})
			wantStatus(t, h.do(http.MethodGet, "/x/big.iso"), http.StatusBadGateway)
			h.assertEmptyRoot()
			if k := h.eventKinds(); !slices.Equal(k, []string{KindParallelFail}) {
				t.Fatalf("events %v", k)
			}
		})
	}
}

func TestParallelNeedsValidator(t *testing.T) {
	data := bytes.Repeat([]byte("v"), 2<<20)
	var ranged atomic.Int64
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			ranged.Add(1)
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", `W/"weak"`)
		w.Write(data)
	})
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) { od.FetchConnections, od.ParallelMinMB = 4, 1 })
	wantAccel(t, h.do(http.MethodGet, "/f"), "/__od-static/od/f")
	if ranged.Load() != 0 {
		t.Fatal("parallel download without a strong validator")
	}
}

func TestHeadPassthrough(t *testing.T) {
	var methods sync.Map
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		methods.Store(r.Method, true)
		if r.URL.Path == "/base/missing" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"e1"`)
		http.ServeContent(w, r, "", modTime, strings.NewReader("0123456789"))
	})
	h := newHarness(t, o, nil)
	rec := h.do(http.MethodHead, "/some/file")
	wantStatus(t, rec, 200)
	if rec.Header().Get("Content-Length") != "10" || rec.Header().Get("ETag") != `"e1"` ||
		rec.Header().Get("Last-Modified") != modTime.Format(http.TimeFormat) || rec.Header().Get("X-Accel-Redirect") != "" {
		t.Fatalf("headers %v", rec.Header())
	}
	if rec.Body.Len() != 0 {
		t.Fatal("HEAD answer has a body")
	}
	wantStatus(t, h.do(http.MethodHead, "/missing"), 404)
	if _, ok := methods.Load(http.MethodGet); ok {
		t.Fatal("HEAD triggered a GET")
	}
	h.assertEmptyRoot()
	// A cached file is answered by nginx.
	writeFile(t, filepath.Join(h.root, "cached"), "x")
	wantAccel(t, h.do(http.MethodHead, "/cached"), "/__od-static/od/cached")
}

func TestNegativeCache(t *testing.T) {
	for _, code := range []int{404, 403} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
			h := newHarness(t, o, nil)
			now := time.Now()
			h.f.neg.now = func() time.Time { return now }
			wantStatus(t, h.do(http.MethodGet, "/nope"), code)
			wantStatus(t, h.do(http.MethodGet, "/nope"), code)
			wantStatus(t, h.do(http.MethodHead, "/nope"), code)
			if o.hits.Load() != 1 {
				t.Fatalf("origin hits %d, want 1", o.hits.Load())
			}
			now = now.Add(61 * time.Second)
			wantStatus(t, h.do(http.MethodGet, "/nope"), code)
			if o.hits.Load() != 2 {
				t.Fatalf("origin hits %d after expiry, want 2", o.hits.Load())
			}
			if k := h.eventKinds(); !slices.Equal(k, []string{KindFetchFail, KindNegCache, KindFetchFail}) {
				t.Fatalf("events %v", k)
			}
			h.assertEmptyRoot()
		})
	}
}

func TestNegCacheBounded(t *testing.T) {
	c := newNegCache(time.Minute, 3)
	for i := range 5 {
		c.put(strconv.Itoa(i), 404)
	}
	if c.len() != 3 {
		t.Fatalf("len %d", c.len())
	}
	if _, ok := c.get("0"); ok {
		t.Fatal("oldest entry kept")
	}
	c.get("2") // touch: 3 becomes the oldest
	c.put("5", 403)
	if _, ok := c.get("3"); ok {
		t.Fatal("LRU order not respected")
	}
	if st, ok := c.get("5"); !ok || st != 403 {
		t.Fatalf("get 5 = %d %v", st, ok)
	}
}

func TestConcurrencyLimit503(t *testing.T) {
	gate := make(chan struct{})
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/base/slow" {
			<-gate
		}
		io.WriteString(w, "x")
	})
	h := newHarness(t, o, func(od *config.OnDemand, opts *Options) {
		od.MaxConcurrent = 1
		opts.SemaphoreWait = 100 * time.Millisecond
	})
	done := make(chan int)
	go func() { done <- h.do(http.MethodGet, "/slow").Code }()
	time.Sleep(100 * time.Millisecond)
	rec := h.do(http.MethodGet, "/other")
	wantStatus(t, rec, 503)
	if rec.Header().Get("Retry-After") != "5" {
		t.Fatal("no Retry-After")
	}
	close(gate)
	if c := <-done; c != 200 {
		t.Fatalf("slow request %d", c)
	}
	wantAccel(t, h.do(http.MethodGet, "/other"), "/__od-static/od/other")
}

func TestRootUnavailable(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/a": "a"}, modTime))
	h := newHarness(t, o, nil)
	od := h.f.mirror("od").cfg
	od.Root = filepath.Join(h.root, "not-mounted")
	if err := h.f.Reload([]config.OnDemand{od}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, h.do(http.MethodGet, "/a"), 503)
	if _, err := os.Stat(od.Root); err == nil {
		t.Fatal("missing root was created")
	}
}

func TestEventLogRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ondemand", EventLogName)
	l, err := OpenEventLog(p, 300, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for i := range 20 {
		if err := l.Write(Event{Mirror: "od", Path: fmt.Sprintf("f%d", i), Kind: KindFetchOK, Status: 200}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{p, p + ".1", p + ".2"} {
		fi, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() > 300 {
			t.Fatalf("%s is %d bytes", name, fi.Size())
		}
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Fatal("kept more than 2 rotations")
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), `"path":"f19"`) || !strings.Contains(string(b), `"kind":"fetch_ok"`) || !strings.Contains(string(b), `"ts":"`) {
		t.Fatalf("last line missing: %s", b)
	}
}

func TestReloadKeepsUsageAndRejectsBadOrigin(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/a": "a"}, modTime))
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) { od.MaxCacheMB = 10 })
	wantAccel(t, h.do(http.MethodGet, "/a"), "/__od-static/od/a")
	good := h.f.mirror("od").cfg
	bad := good
	bad.Origin = "::not a url"
	if err := h.f.Reload([]config.OnDemand{bad}); err == nil {
		t.Fatal("bad origin accepted")
	}
	if h.f.mirror("od").cfg.Origin != good.Origin {
		t.Fatal("failed reload replaced the config")
	}
	if err := h.f.Reload([]config.OnDemand{good}); err != nil {
		t.Fatal(err)
	}
	if h.f.CacheBytes("od") != 1 {
		t.Fatalf("usage %d after reload, want 1", h.f.CacheBytes("od"))
	}
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The old allow_insecure_origin also allowed a plain-http origin (production:
// repo.jetlicense.com). mirrord keeps that only together with insecure_tls.
func TestHTTPOriginOnlyWithInsecureTLS(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		files(map[string]string{"/base/a": "plain"}, modTime)(w, r)
	}))
	t.Cleanup(srv.Close)
	h := newHarness(t, nil, func(od *config.OnDemand, _ *Options) {
		od.Origin = srv.URL + "/base"
		od.AllowPrivateOrigin = true
		od.InsecureTLS = true
		od.MaxFileMB = 4
	})
	wantAccel(t, h.do(http.MethodGet, "/a"), "/__od-static/od/a")
	if b, err := os.ReadFile(filepath.Join(h.root, "a")); err != nil || string(b) != "plain" {
		t.Fatalf("stored %q %v", b, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("origin hits %d", hits.Load())
	}
	strict := h.f.mirror("od").cfg
	strict.InsecureTLS = false
	if err := h.f.Reload([]config.OnDemand{strict}); err == nil {
		t.Fatal("http origin accepted without insecure_tls")
	}
}
