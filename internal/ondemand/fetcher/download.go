package fetcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Download failure classes (wrapped in the errors returned by the copy loops).
var (
	errTooLarge  = errors.New("file larger than max_file_mb")
	errBudget    = errors.New("cache budget exceeded")
	errTruncated = errors.New("byte count does not match Content-Length")
	errSegment   = errors.New("segment failed")
	errPermanent = errors.New("permanent")
	// errUnverifiable: a close-delimited HTTP/1.x body (no Content-Length,
	// not chunked) ends with a plain EOF even when the connection dropped,
	// so its completeness cannot be checked and it is never stored.
	errUnverifiable = errors.New("origin sent a close-delimited body (no Content-Length, not chunked); completeness cannot be verified")
)

// isPolicyError reports a refusal of the fetcher's own origin policy (a
// redirect to a host that is not allowed, a forbidden address): the origin is
// not "down", so no stale copy is served and the answer is 502.
func isPolicyError(err error) bool {
	return errors.Is(err, ErrRedirectBlocked) || errors.Is(err, ErrForbiddenAddress)
}

// fetch downloads rel from the origin into target (old = the existing stale
// copy or nil) and maps the result to the client's answer. Called with the
// path's single-flight lock held. allowStale permits serving old when the
// origin is unreachable or answers 5xx (and on local I/O errors); a 4xx, a
// blocked redirect or a forbidden address is never hidden behind a stale
// copy. A miss whose origin is unreachable answers 504, as the old system.
func (f *Fetcher) fetch(ctx context.Context, m *mirror, rel, target string, old fs.FileInfo, allowStale bool) outcome {
	start := time.Now()
	ev := func(kind string, status int, n int64, err error) {
		e := Event{Mirror: m.cfg.ID, Path: rel, Kind: kind, Status: status, Bytes: n, MS: time.Since(start).Milliseconds()}
		if err != nil {
			e.Error = truncate(err.Error(), 300)
		}
		f.event(e)
	}
	timer := time.NewTimer(f.opts.SemaphoreWait)
	defer timer.Stop()
	select {
	case m.sem <- struct{}{}:
	case <-timer.C:
		ev(KindFetchFail, http.StatusServiceUnavailable, 0, errors.New("max_concurrent slots busy"))
		return outcome{status: http.StatusServiceUnavailable, header: map[string]string{"Retry-After": "5"}}
	case <-ctx.Done():
		return statusOutcome(http.StatusServiceUnavailable)
	}
	defer func() { <-m.sem }()

	// Downloads are detached from the client: a completed fetch also serves
	// the requests waiting on the same path. The fetcher's base context
	// cancels them on shutdown, the idle watchdog on a silent origin.
	dctx, cancel := context.WithCancel(f.baseCtx)
	defer cancel()
	url := m.base + "/" + EscapePath(rel)
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, url, nil)
	if err != nil {
		ev(KindFetchFail, http.StatusBadGateway, 0, err)
		return statusOutcome(http.StatusBadGateway)
	}
	req.Header.Set("User-Agent", UserAgent)
	if old != nil {
		// Revalidate with the origin's own validators; the mtime is our
		// download time and only a fallback (no xattr support, old files).
		if v := loadValidators(target); !v.empty() {
			if v.etag != "" {
				req.Header.Set("If-None-Match", v.etag)
			}
			if v.lastModified != "" {
				req.Header.Set("If-Modified-Since", v.lastModified)
			}
		} else {
			req.Header.Set("If-Modified-Since", old.ModTime().UTC().Format(http.TimeFormat))
		}
	}
	// failure: origin down or local error — stale copy if allowed, else code.
	failure := func(kind string, code int, err error) outcome {
		if allowStale && old != nil {
			ev(KindStaleServed, http.StatusOK, 0, err)
			return accelOutcome(m, rel)
		}
		ev(kind, code, 0, err)
		return statusOutcome(code)
	}
	// refuse: an answer that a stale copy must not hide.
	refuse := func(code int, err error) outcome {
		ev(KindFetchFail, code, 0, err)
		return statusOutcome(code)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		if isPolicyError(err) {
			return refuse(http.StatusBadGateway, fmt.Errorf("origin request: %w", err))
		}
		return failure(KindFetchFail, http.StatusGatewayTimeout, fmt.Errorf("origin request: %w", err))
	}
	defer resp.Body.Close()

	switch code := resp.StatusCode; {
	case code == http.StatusNotModified && old != nil:
		now := time.Now()
		if err := os.Chtimes(target, now, now); err != nil {
			f.log.Warn("touch revalidated file", "mirror", m.cfg.ID, "path", rel, "err", err)
		}
		updateValidators(target, resp.Header)
		ev(KindNotModified, http.StatusOK, 0, nil)
		return accelOutcome(m, rel)
	case code == http.StatusNotFound || code == http.StatusForbidden:
		f.neg.put(negKey(m.cfg.ID, rel), code)
		ev(KindFetchFail, code, 0, nil)
		return statusOutcome(code)
	case code >= 500:
		return failure(KindFetchFail, http.StatusBadGateway, fmt.Errorf("origin status %d", code))
	case code >= 400:
		return refuse(code, fmt.Errorf("origin status %d", code)) // 410, 451, 401…: passed through
	case code != http.StatusOK:
		return refuse(http.StatusBadGateway, fmt.Errorf("origin status %d", code))
	}
	if resp.ContentLength < 0 && resp.ProtoMajor == 1 && !slices.Contains(resp.TransferEncoding, "chunked") {
		return failure(KindFetchFail, http.StatusBadGateway, errUnverifiable)
	}

	maxBytes := int64(m.cfg.MaxFileMB) << 20
	cl := resp.ContentLength // -1 = unknown (chunked)
	if cl > maxBytes {
		ev(KindFetchFail, http.StatusRequestEntityTooLarge, 0, fmt.Errorf("Content-Length %d", cl))
		return statusOutcome(http.StatusRequestEntityTooLarge)
	}
	var oldSize int64
	if old != nil {
		oldSize = old.Size()
	}
	res := m.usage.reserve(int64(m.cfg.MaxCacheMB)<<20, oldSize)
	defer res.release()
	if cl >= 0 && !res.add(cl) {
		ev(KindFetchFail, http.StatusInsufficientStorage, 0, fmt.Errorf("Content-Length %d, cached %d", cl, m.usage.get()))
		return statusOutcome(http.StatusInsufficientStorage)
	}

	validator := rangeValidator(resp.Header)
	nconn := min(maxFetchConnections, max(1, m.cfg.FetchConnections))
	parallel := old == nil && nconn > 1 && cl > 0 && cl >= int64(m.cfg.ParallelMinMB)<<20 &&
		strings.Contains(resp.Header.Get("Accept-Ranges"), "bytes") && validator != ""

	dir := filepath.Dir(target)
	var created []string
	cleanupDirs := func() {
		for _, d := range created { // deepest first; stops being useful once one is non-empty
			if os.Remove(d) != nil {
				return
			}
		}
	}
	var tmp *os.File
	// A concurrent failed download or purge-all may remove an empty
	// directory between MkdirAll and CreateTemp: retry once on ENOENT.
	for attempt := 0; ; attempt++ {
		created = dirsToCreate(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			cleanupDirs()
			f.hintPermission(m, err)
			return failure(KindFetchFail, http.StatusBadGateway, fmt.Errorf("create directory: %w", err))
		}
		// Re-check the resolved parent now that it exists.
		if t2, err := SafeTarget(m.cfg.Root, rel); err != nil || t2 != target {
			cleanupDirs()
			return refuse(http.StatusBadRequest, fmt.Errorf("path changed during fetch: %v", err))
		}
		if f.testHookBeforeTemp != nil {
			f.testHookBeforeTemp(dir)
		}
		tmp, err = os.CreateTemp(dir, TempPrefix+"*.part")
		if err == nil {
			break
		}
		if errors.Is(err, fs.ErrNotExist) && attempt == 0 {
			continue
		}
		cleanupDirs()
		f.hintPermission(m, err)
		return failure(KindFetchFail, http.StatusBadGateway, fmt.Errorf("create temp file: %w", err))
	}
	tmpName := tmp.Name()
	published := false
	defer func() {
		if !published {
			tmp.Close()
			os.Remove(tmpName)
			cleanupDirs()
		}
	}()

	var n int64
	if parallel {
		resp.Body.Close() // the first answer only provided the metadata
		n, err = f.parallelDownload(dctx, m, url, tmp, cl, validator, nconn)
	} else {
		n, err = f.streamCopy(dctx, cancel, resp.Body, tmp, cl, maxBytes, res)
	}
	if err != nil {
		switch {
		case errors.Is(err, errTooLarge):
			ev(KindFetchFail, http.StatusRequestEntityTooLarge, n, err)
			return statusOutcome(http.StatusRequestEntityTooLarge)
		case errors.Is(err, errBudget):
			ev(KindFetchFail, http.StatusInsufficientStorage, n, err)
			return statusOutcome(http.StatusInsufficientStorage)
		case parallel:
			return failure(KindParallelFail, http.StatusBadGateway, err)
		default:
			return failure(KindFetchFail, http.StatusBadGateway, err)
		}
	}
	saveValidatorsFd(tmp, validatorsFrom(resp.Header))
	if err := publish(tmp, tmpName, target); err != nil {
		return failure(KindFetchFail, http.StatusBadGateway, err)
	}
	published = true
	res.commit(oldSize)
	f.neg.del(negKey(m.cfg.ID, rel))
	kind := KindFetchOK
	if old != nil {
		kind = KindRevalidated
	}
	ev(kind, http.StatusOK, n, nil)
	return accelOutcome(m, rel)
}

// publish makes the temp file durable and moves it into place atomically.
func publish(tmp *os.File, tmpName, target string) error {
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("fsync temp file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	if d, err := os.Open(filepath.Dir(target)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// rangeValidator picks the If-Range value: a strong ETag, else Last-Modified.
// "" means the file cannot be fetched in ranges safely.
func rangeValidator(h http.Header) string {
	if et := h.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
		return et
	}
	return h.Get("Last-Modified")
}

// idleReader cancels the download when a Read blocks longer than d.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	d     time.Duration
}

func (ir *idleReader) Read(p []byte) (int, error) {
	ir.timer.Reset(ir.d)
	return ir.r.Read(p)
}

// streamCopy copies a single response body into dst, enforcing the size cap,
// the cache budget for bodies without Content-Length, and cl (when ≥ 0).
func (f *Fetcher) streamCopy(ctx context.Context, cancel context.CancelFunc, body io.Reader, dst io.Writer, cl, maxBytes int64, res *reservation) (int64, error) {
	t := time.AfterFunc(f.opts.IdleReadTimeout, cancel)
	defer t.Stop()
	r := &idleReader{r: body, timer: t, d: f.opts.IdleReadTimeout}
	buf := make([]byte, 64<<10)
	var n int64
	for {
		k, rerr := r.Read(buf)
		if k > 0 {
			n += int64(k)
			switch {
			case n > maxBytes:
				return n, errTooLarge
			case cl >= 0 && n > cl:
				return n, fmt.Errorf("%w: more than %d bytes", errTruncated, cl)
			case cl < 0 && !res.add(int64(k)):
				return n, errBudget
			}
			if _, err := dst.Write(buf[:k]); err != nil {
				return n, fmt.Errorf("write temp file: %w", err)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return n, fmt.Errorf("download aborted after %d bytes: %w", n, ctx.Err())
			}
			return n, fmt.Errorf("read origin body after %d bytes: %w", n, rerr)
		}
	}
	if cl >= 0 && n != cl {
		return n, fmt.Errorf("%w: got %d of %d bytes", errTruncated, n, cl)
	}
	return n, nil
}

// parallelDownload fetches size bytes in nconn ranged segments written with
// WriteAt. Every segment sends If-Range so a file that changes at the origin
// cannot be assembled from mixed versions. Any failure fails the whole file.
func (f *Fetcher) parallelDownload(ctx context.Context, m *mirror, url string, dst io.WriterAt, size int64, validator string, nconn int) (int64, error) {
	n := int64(nconn)
	if size < n {
		n = size
	}
	step := size / n
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	for i := int64(0); i < n; i++ {
		s, e := i*step, (i+1)*step-1
		if i == n-1 {
			e = size - 1
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.segment(ctx, m, url, dst, s, e, size, validator); err != nil {
				once.Do(func() { firstErr = err; cancel() })
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return 0, firstErr
	}
	return size, nil
}

// segment downloads bytes s..e with retries.
func (f *Fetcher) segment(ctx context.Context, m *mirror, url string, dst io.WriterAt, s, e, size int64, validator string) error {
	var last error
	for attempt := 0; attempt < f.opts.SegmentRetries; attempt++ {
		if attempt > 0 {
			t := time.NewTimer(f.opts.SegmentDelay * time.Duration(attempt))
			select {
			case <-ctx.Done():
				t.Stop()
				return fmt.Errorf("%w %d-%d: %w", errSegment, s, e, ctx.Err())
			case <-t.C:
			}
		}
		last = f.segmentOnce(ctx, m, url, dst, s, e, size, validator)
		if last == nil {
			return nil
		}
		if errors.Is(last, errPermanent) || ctx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("%w %d-%d: %w", errSegment, s, e, last)
}

func (f *Fetcher) segmentOnce(ctx context.Context, m *mirror, url string, dst io.WriterAt, s, e, size int64, validator string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", errPermanent, err)
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", s, e))
	req.Header.Set("If-Range", validator)
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		return fmt.Errorf("%w: origin answered 200 to a ranged request (file changed?)", errPermanent)
	case http.StatusNotFound, http.StatusForbidden, http.StatusRequestedRangeNotSatisfiable:
		return fmt.Errorf("%w: status %d", errPermanent, resp.StatusCode)
	default:
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	want := e - s + 1
	if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes %d-%d/%d", s, e, size) {
		if gs, ge, gt, ok := parseContentRange(cr); !ok || gs != s || ge != e || gt != size {
			return fmt.Errorf("unexpected Content-Range %q", cr)
		}
	}
	if resp.ContentLength >= 0 && resp.ContentLength != want {
		return fmt.Errorf("segment Content-Length %d, want %d", resp.ContentLength, want)
	}
	t := time.AfterFunc(f.opts.IdleReadTimeout, cancel)
	defer t.Stop()
	r := &idleReader{r: resp.Body, timer: t, d: f.opts.IdleReadTimeout}
	buf := make([]byte, 64<<10)
	off := s
	for {
		k, rerr := r.Read(buf)
		if k > 0 {
			if off+int64(k) > e+1 {
				return fmt.Errorf("%w: segment longer than %d bytes", errTruncated, want)
			}
			if _, err := dst.WriteAt(buf[:k], off); err != nil {
				return fmt.Errorf("%w: write temp file: %w", errPermanent, err)
			}
			off += int64(k)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read segment: %w", rerr)
		}
	}
	if got := off - s; got != want {
		return fmt.Errorf("%w: segment got %d of %d bytes", errTruncated, got, want)
	}
	return nil
}

// parseContentRange parses "bytes first-last/total" (total must be known).
func parseContentRange(v string) (first, last, total int64, ok bool) {
	rest, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	rng, tot, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false
	}
	a, b, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, 0, false
	}
	var err1, err2, err3 error
	first, err1 = strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	last, err2 = strconv.ParseInt(strings.TrimSpace(b), 10, 64)
	total, err3 = strconv.ParseInt(strings.TrimSpace(tot), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || first < 0 || last < first || total <= last {
		return 0, 0, 0, false
	}
	return first, last, total, true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
