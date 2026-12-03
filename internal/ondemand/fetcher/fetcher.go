package fetcher

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// MirrorHeader names the instant mirror of a request (set by nginx).
const MirrorHeader = "X-OD-Mirror"

// UserAgent is sent to every origin (same as the old fetcher).
const UserAgent = "HostBaranMirror/1.0"

// Defaults for Options.
const (
	DefaultSemaphoreWait   = 30 * time.Second
	DefaultNegTTL          = 60 * time.Second
	DefaultNegMax          = 10000
	DefaultIdleReadTimeout = 300 * time.Second
	DefaultHeaderTimeout   = 120 * time.Second
	DefaultSegmentRetries  = 3
	DefaultSegmentDelay    = 500 * time.Millisecond
	DefaultRescanInterval  = 15 * time.Minute
	DefaultRootCheckTTL    = 5 * time.Second
	maxFetchConnections    = 16
	// writableProbeMax bounds the directories checked for write access at
	// reload (a hint for cache trees still owned by root after migration).
	writableProbeMax = 20000
)

// Options configure a Fetcher. Zero values select the defaults.
type Options struct {
	// EventLog receives fetch events; nil disables the event log.
	EventLog *EventLog
	Logger   *slog.Logger

	SemaphoreWait   time.Duration // wait for a per-mirror download slot before 503
	NegTTL          time.Duration // negative cache lifetime
	NegMax          int           // negative cache capacity
	IdleReadTimeout time.Duration // abort a download when the origin sends nothing this long
	HeaderTimeout   time.Duration // wait for origin response headers
	SegmentRetries  int           // attempts per parallel segment
	SegmentDelay    time.Duration // backoff unit between segment attempts
	// RescanInterval resynchronises the max_cache_mb counters with the disk
	// (files removed or added behind the fetcher's back); < 0 disables.
	RescanInterval time.Duration
	// RootCheck, when set, must confirm that a mirror root is on its mounted
	// volume (cmd/mirrord wires internal/volume's mount and UUID checks); an
	// error answers 503 so nothing is downloaded onto the bare mountpoint.
	// Results are cached for RootCheckTTL (default 5 s).
	RootCheck    func(root string) error
	RootCheckTTL time.Duration
	// TempMaxAge: at start, leftover temp files (TempPrefix) older than
	// this are removed from every root in the background (default
	// DefaultTempMaxAge; < 0 disables).
	TempMaxAge time.Duration

	// Test hooks.
	RootCAs *x509.CertPool // trust store for origins (nil = system)
	Lookup  LookupFunc     // DNS resolver (nil = system resolver)
}

// Fetcher is the miss handler. Create it with New; it is safe for concurrent use.
type Fetcher struct {
	opts    Options
	log     *slog.Logger
	events  *EventLog
	flights *flightGroup
	neg     *negCache

	mirrors atomic.Pointer[map[string]*mirror]

	reloadMu sync.Mutex
	usages   map[string]*usage // by root; survives reloads

	rootMu  sync.Mutex
	rootChk map[string]rootCheck // RootCheck results by root

	baseCtx context.Context
	cancel  context.CancelFunc

	cleanWG sync.WaitGroup // startup temp cleanup (cleanup.go)

	testHookBeforeTemp func(dir string) // tests: runs between MkdirAll and CreateTemp
}

type rootCheck struct {
	err error
	at  time.Time
}

// mirror is the runtime state of one configured instant mirror.
type mirror struct {
	cfg    config.OnDemand
	base   string // origin without trailing slash
	client *http.Client
	sem    chan struct{}
	usage  *usage
}

// New builds a Fetcher for the given instant mirrors (disabled ones answer 404).
// The cache size of every mirror with a budget is scanned before returning.
func New(mirrors []config.OnDemand, opts Options) (*Fetcher, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.SemaphoreWait <= 0 {
		opts.SemaphoreWait = DefaultSemaphoreWait
	}
	if opts.NegTTL <= 0 {
		opts.NegTTL = DefaultNegTTL
	}
	if opts.NegMax <= 0 {
		opts.NegMax = DefaultNegMax
	}
	if opts.IdleReadTimeout <= 0 {
		opts.IdleReadTimeout = DefaultIdleReadTimeout
	}
	if opts.HeaderTimeout <= 0 {
		opts.HeaderTimeout = DefaultHeaderTimeout
	}
	if opts.SegmentRetries <= 0 {
		opts.SegmentRetries = DefaultSegmentRetries
	}
	if opts.SegmentDelay <= 0 {
		opts.SegmentDelay = DefaultSegmentDelay
	}
	if opts.RescanInterval == 0 {
		opts.RescanInterval = DefaultRescanInterval
	}
	if opts.RootCheckTTL <= 0 {
		opts.RootCheckTTL = DefaultRootCheckTTL
	}
	if opts.TempMaxAge == 0 {
		opts.TempMaxAge = DefaultTempMaxAge
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &Fetcher{
		opts: opts, log: opts.Logger, events: opts.EventLog,
		flights: newFlightGroup(), neg: newNegCache(opts.NegTTL, opts.NegMax),
		usages: map[string]*usage{}, rootChk: map[string]rootCheck{}, baseCtx: ctx, cancel: cancel,
	}
	if err := f.Reload(mirrors); err != nil {
		cancel()
		return nil, err
	}
	if opts.RescanInterval > 0 {
		go f.rescanLoop(ctx, opts.RescanInterval)
	}
	f.cleanTempAtStart()
	return f, nil
}

// rescanLoop periodically recounts the bytes under every root that has a
// cache budget, keeping the bytes of downloads in flight.
func (f *Fetcher) rescanLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.rescan()
		}
	}
}

// rescan recounts the budgeted roots once.
func (f *Fetcher) rescan() {
	p := f.mirrors.Load()
	if p == nil {
		return
	}
	done := map[*usage]bool{}
	for _, m := range *p {
		if m.cfg.MaxCacheMB <= 0 || done[m.usage] {
			continue
		}
		done[m.usage] = true
		n, err := scanRoot(m.cfg.Root)
		if err != nil {
			f.log.Warn("cache rescan failed", "mirror", m.cfg.ID, "err", err)
			continue
		}
		m.usage.setScanned(n)
	}
}

// checkRoot runs Options.RootCheck for root, cached for RootCheckTTL.
func (f *Fetcher) checkRoot(root string) error {
	if f.opts.RootCheck == nil {
		return nil
	}
	f.rootMu.Lock()
	defer f.rootMu.Unlock()
	if c, ok := f.rootChk[root]; ok && time.Since(c.at) < f.opts.RootCheckTTL {
		return c.err
	}
	err := f.opts.RootCheck(root)
	f.rootChk[root] = rootCheck{err: err, at: time.Now()}
	return err
}

// hintPermission logs the likely cause of a permission error while storing
// a file: cache trees created by the old root-run fetcher.
func (f *Fetcher) hintPermission(m *mirror, err error) {
	if errors.Is(err, fs.ErrPermission) {
		f.log.Error("cannot write into the instant-mirror root; is the tree owned by the fetch user? (chown -R <fetch_user> <root>)",
			"mirror", m.cfg.ID, "root", m.cfg.Root, "err", err)
	}
}

// probeWritable logs directories under root the fetcher cannot write to
// (bounded walk). The old fetcher ran as root, so trees it created are
// root:root 0755 and every miss below them would fail with EACCES.
func (f *Fetcher) probeWritable(id, root string) {
	var bad, seen int
	var first string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if seen++; seen > writableProbeMax {
			return filepath.SkipAll
		}
		if unix.Access(p, unix.W_OK) != nil {
			if bad++; first == "" {
				first = p
			}
		}
		return nil
	})
	if bad > 0 {
		f.log.Error("instant-mirror root has directories the fetcher cannot write to; misses below them fail (chown -R <fetch_user> <root>)",
			"mirror", id, "root", root, "unwritable_dirs", bad, "first", first, "checked", min(seen, writableProbeMax))
	}
}

// Close aborts in-flight downloads and the startup temp cleanup. The event
// log is owned by the caller.
func (f *Fetcher) Close() {
	f.cancel()
	f.cleanWG.Wait()
}

// Reload replaces the mirror set. Mirrors are expected to be validated by
// internal/config; an origin that does not parse is an error and the previous
// set stays active. Per-root usage counters survive reloads.
func (f *Fetcher) Reload(mirrors []config.OnDemand) error {
	f.reloadMu.Lock()
	defer f.reloadMu.Unlock()
	next := make(map[string]*mirror, len(mirrors))
	for _, o := range mirrors {
		u, err := url.Parse(o.Origin)
		if err != nil || u.Host == "" || !(u.Scheme == "https" || (u.Scheme == "http" && o.InsecureTLS)) {
			return fmt.Errorf("instant mirror %s: bad origin %q", o.ID, o.Origin)
		}
		if _, dup := next[o.ID]; dup {
			return fmt.Errorf("instant mirror %s: duplicate id", o.ID)
		}
		allowed := map[string]bool{strings.ToLower(u.Hostname()): true}
		for _, h := range o.RedirectHosts {
			allowed[strings.ToLower(strings.Trim(h, "."))] = true
		}
		us := f.usages[o.Root]
		if us == nil {
			us = &usage{}
			f.usages[o.Root] = us
		}
		if o.MaxCacheMB > 0 && !us.scanned {
			n, err := scanRoot(o.Root)
			if err != nil {
				f.log.Warn("cache scan failed; budget counts from 0", "mirror", o.ID, "err", err)
			} else {
				us.setScanned(n)
			}
		}
		if o.Enabled {
			go f.probeWritable(o.ID, o.Root)
		}
		sem := make(chan struct{}, max(1, o.MaxConcurrent))
		if old := f.mirrors.Load(); old != nil {
			if om, ok := (*old)[o.ID]; ok && om.cfg.MaxConcurrent == o.MaxConcurrent {
				sem = om.sem // keep in-flight slots counted
			}
		}
		next[o.ID] = &mirror{
			cfg:  o,
			base: strings.TrimRight(o.Origin, "/"),
			client: newOriginClient(clientConfig{
				allowPrivate: o.AllowPrivateOrigin, insecureTLS: o.InsecureTLS, allowedHosts: allowed,
				rootCAs: f.opts.RootCAs, lookup: f.opts.Lookup, headerWait: f.opts.HeaderTimeout,
			}),
			sem:   sem,
			usage: us,
		}
	}
	if old := f.mirrors.Swap(&next); old != nil {
		for _, m := range *old {
			m.client.CloseIdleConnections()
		}
	}
	return nil
}

func (f *Fetcher) mirror(id string) *mirror {
	p := f.mirrors.Load()
	if p == nil {
		return nil
	}
	return (*p)[id]
}

// CacheBytes is the current usage counter of an instant mirror (tests, status).
func (f *Fetcher) CacheBytes(id string) int64 {
	if m := f.mirror(id); m != nil {
		return m.usage.get()
	}
	return 0
}

func negKey(id, rel string) string { return id + "\x00" + rel }

// event writes to the event log, never failing the request.
func (f *Fetcher) event(e Event) {
	f.log.Debug("fetch event", "mirror", e.Mirror, "path", e.Path, "kind", e.Kind, "status", e.Status, "bytes", e.Bytes, "err", e.Error)
	if f.events == nil {
		return
	}
	if err := f.events.Write(e); err != nil {
		f.log.Warn("event log write failed", "err", err)
	}
}

// outcome is how a request is answered.
type outcome struct {
	status int
	accel  string            // X-Accel-Redirect value when status is 200
	header map[string]string // extra headers
}

func accelOutcome(m *mirror, rel string) outcome {
	return outcome{status: http.StatusOK, accel: AccelPath(m.cfg.ID, rel)}
}

func statusOutcome(code int) outcome { return outcome{status: code} }

// ServeHTTP handles GET and HEAD requests from nginx.
func (f *Fetcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeStatus(w, http.StatusMethodNotAllowed)
		return
	}
	m := f.mirror(r.Header.Get(MirrorHeader))
	if m == nil || !m.cfg.Enabled {
		writeStatus(w, http.StatusNotFound)
		return
	}
	rel := requestRel(r.URL.Path)
	if static := strings.Trim(StaticPrefix, "/"); rel == static || strings.HasPrefix(rel, static+"/") {
		writeStatus(w, http.StatusNotFound) // internal location, never served here
		return
	}
	if err := ValidRel(rel); err != nil {
		writeStatus(w, http.StatusBadRequest)
		return
	}
	if fi, err := os.Stat(m.cfg.Root); err != nil || !fi.IsDir() {
		f.log.Error("instant mirror root unavailable", "mirror", m.cfg.ID, "root", m.cfg.Root, "err", err)
		writeStatus(w, http.StatusServiceUnavailable)
		return
	}
	if err := f.checkRoot(m.cfg.Root); err != nil {
		f.log.Error("instant mirror volume not mounted; refusing to write onto the mountpoint", "mirror", m.cfg.ID, "root", m.cfg.Root, "err", err)
		writeStatus(w, http.StatusServiceUnavailable)
		return
	}
	target, err := SafeTarget(m.cfg.Root, rel)
	if err != nil {
		writeStatus(w, http.StatusBadRequest)
		return
	}
	var out outcome
	if r.Method == http.MethodHead {
		out = f.head(r.Context(), m, rel, target, w.Header())
	} else {
		out = f.get(r.Context(), m, rel, target)
	}
	for k, v := range out.header {
		w.Header().Set(k, v)
	}
	if out.status == http.StatusOK && out.accel != "" {
		w.Header().Set("X-Accel-Redirect", out.accel)
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(out.status)
		return
	}
	writeStatus(w, out.status)
}

func writeStatus(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_, _ = fmt.Fprintln(w, http.StatusText(code))
}

// get decides between the local copy and a download, under the path's
// single-flight lock.
func (f *Fetcher) get(ctx context.Context, m *mirror, rel, target string) outcome {
	nk := negKey(m.cfg.ID, rel)
	if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
		if st, ok := f.neg.get(nk); ok {
			f.event(Event{Mirror: m.cfg.ID, Path: rel, Kind: KindNegCache, Status: st})
			return statusOutcome(st)
		}
	}
	release, err := f.flights.acquire(ctx, target)
	if err != nil {
		return statusOutcome(http.StatusServiceUnavailable)
	}
	defer release()

	fi, err := os.Lstat(target)
	switch {
	case err == nil && !fi.Mode().IsRegular():
		return statusOutcome(http.StatusNotFound)
	case err == nil:
		ttl := m.cfg.TTL.Duration
		age := time.Since(fi.ModTime())
		if ttl <= 0 || age < ttl {
			return accelOutcome(m, rel)
		}
		return f.fetch(ctx, m, rel, target, fi, age < ttl+m.cfg.StaleGrace.Duration)
	case errors.Is(err, fs.ErrNotExist):
		if st, ok := f.neg.get(nk); ok { // a previous holder may have just failed
			f.event(Event{Mirror: m.cfg.ID, Path: rel, Kind: KindNegCache, Status: st})
			return statusOutcome(st)
		}
		return f.fetch(ctx, m, rel, target, nil, false)
	default:
		f.log.Error("stat cached file", "mirror", m.cfg.ID, "path", rel, "err", err)
		return statusOutcome(http.StatusInternalServerError)
	}
}

// head answers a HEAD: a local file is served by nginx (accel); a miss is
// forwarded to the origin and nothing is stored.
func (f *Fetcher) head(ctx context.Context, m *mirror, rel, target string, h http.Header) outcome {
	if fi, err := os.Lstat(target); err == nil {
		if fi.Mode().IsRegular() {
			return accelOutcome(m, rel)
		}
		return statusOutcome(http.StatusNotFound)
	}
	if st, ok := f.neg.get(negKey(m.cfg.ID, rel)); ok {
		return statusOutcome(st)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, m.base+"/"+EscapePath(rel), nil)
	if err != nil {
		return statusOutcome(http.StatusBadGateway)
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := m.client.Do(req)
	if err != nil {
		f.log.Info("HEAD to origin failed", "mirror", m.cfg.ID, "path", rel, "err", err)
		if isPolicyError(err) {
			return statusOutcome(http.StatusBadGateway)
		}
		return statusOutcome(http.StatusGatewayTimeout)
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		for _, k := range []string{"Content-Length", "Last-Modified", "ETag", "Content-Type", "Accept-Ranges"} {
			if v := resp.Header.Get(k); v != "" {
				h.Set(k, v)
			}
		}
		return statusOutcome(http.StatusOK)
	case http.StatusNotFound, http.StatusForbidden:
		return statusOutcome(resp.StatusCode)
	default:
		return statusOutcome(http.StatusBadGateway)
	}
}

// dirsToCreate lists the missing ancestors of dir up to (excluding) the first
// existing one, deepest first, so a failed download can remove what it made.
func dirsToCreate(dir string) []string {
	var out []string
	for {
		if _, err := os.Lstat(dir); err == nil {
			return out
		}
		out = append(out, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			return out
		}
		dir = parent
	}
}
