package fetcher

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// origin is an httptest TLS origin that counts requests.
type origin struct {
	*httptest.Server
	hits    atomic.Int64
	handler atomic.Pointer[http.HandlerFunc]
}

func newOrigin(t *testing.T, h http.HandlerFunc) *origin {
	t.Helper()
	o := &origin{}
	o.handler.Store(&h)
	o.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.hits.Add(1)
		(*o.handler.Load())(w, r)
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *origin) set(h http.HandlerFunc) { o.handler.Store(&h) }

// files serves a fixed map path → content with Last-Modified and IMS support.
func files(content map[string]string, mod time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := content[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", mod, strings.NewReader(c))
	}
}

type harness struct {
	t      *testing.T
	f      *Fetcher
	root   string
	events string
	pool   *x509.CertPool
}

// odFor is a test instant mirror pointing at o (private origin allowed).
func odFor(o *origin, root string) config.OnDemand {
	return config.OnDemand{
		ID: "od", Enabled: true, Origin: o.URL + "/base", Root: root,
		MaxConcurrent: 4, MaxFileMB: 64, FetchConnections: 1, ParallelMinMB: 2,
		AllowPrivateOrigin: true, StaleGrace: config.Duration{Duration: 24 * time.Hour},
	}
}

func newHarness(t *testing.T, o *origin, mutate func(*config.OnDemand, *Options)) *harness {
	t.Helper()
	root := t.TempDir()
	h := &harness{t: t, root: root, events: filepath.Join(t.TempDir(), "ondemand", EventLogName)}
	el, err := OpenEventLog(h.events, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { el.Close() })
	opts := Options{
		EventLog: el, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		SegmentDelay: 5 * time.Millisecond, SemaphoreWait: time.Second,
	}
	var od config.OnDemand
	if o != nil {
		h.pool = x509.NewCertPool()
		h.pool.AddCert(o.Certificate())
		opts.RootCAs = h.pool
		od = odFor(o, root)
	} else {
		od = config.OnDemand{ID: "od", Enabled: true, Origin: "https://origin.invalid", Root: root, MaxConcurrent: 1, MaxFileMB: 1}
	}
	if mutate != nil {
		mutate(&od, &opts)
	}
	f, err := New([]config.OnDemand{od}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	h.f = f
	return h
}

func (h *harness) do(method, path string) *httptest.ResponseRecorder {
	return h.doMirror(method, "od", path)
}

func (h *harness) doMirror(method, mirror, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://fetcher"+path, nil)
	if mirror != "" {
		req.Header.Set(MirrorHeader, mirror)
	}
	rec := httptest.NewRecorder()
	h.f.ServeHTTP(rec, req)
	return rec
}

func (h *harness) read(rel string) string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.root, rel))
	if err != nil {
		h.t.Fatalf("read cached %s: %v", rel, err)
	}
	return string(b)
}

func (h *harness) eventKinds() []string {
	h.t.Helper()
	f, err := os.Open(h.events)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	var kinds []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			h.t.Fatalf("bad event line %q: %v", sc.Text(), err)
		}
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

// assertNoFiles fails if anything except the given dirs exists under root.
func (h *harness) assertEmptyRoot() {
	h.t.Helper()
	ents, err := os.ReadDir(h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	if len(ents) != 0 {
		var names []string
		_ = filepath.WalkDir(h.root, func(p string, d os.DirEntry, _ error) error {
			names = append(names, strings.TrimPrefix(p, h.root))
			return nil
		})
		h.t.Fatalf("root not empty: %v", names)
	}
}

func wantAccel(t *testing.T, rec *httptest.ResponseRecorder, accel string) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Header().Get("X-Accel-Redirect") != accel {
		t.Fatalf("got %d accel=%q body=%q, want 200 accel=%q", rec.Code, rec.Header().Get("X-Accel-Redirect"), rec.Body.String(), accel)
	}
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, code int) {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("status %d (accel=%q body=%q), want %d", rec.Code, rec.Header().Get("X-Accel-Redirect"), rec.Body.String(), code)
	}
	if code != http.StatusOK && rec.Header().Get("X-Accel-Redirect") != "" {
		t.Fatalf("error answer carries X-Accel-Redirect")
	}
}

// lookupTo maps every host name to 127.0.0.1 except those in fail.
func lookupTo(fail ...string) LookupFunc {
	return func(_ context.Context, host string) ([]net.IPAddr, error) {
		for _, f := range fail {
			if host == f {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
		}
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
	}
}

func setAge(t *testing.T, p string, age time.Duration) {
	t.Helper()
	ts := time.Now().Add(-age)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
