package fetcher

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultTempMaxAge is the age above which a leftover temp file (a download
// interrupted by a crash or kill) is removed at startup. Live downloads
// write at least every IdleReadTimeout (300 s), so they are never this old.
const DefaultTempMaxAge = time.Hour

// tempCleanMaxEntries bounds the startup walk of one root.
const tempCleanMaxEntries = 2_000_000

// CleanStaleTemp removes the temp files (TempPrefix) under root whose mtime
// is older than maxAge. The walk never follows symlinks, visits at most
// maxEntries entries and stops when ctx is done. It returns the number of
// files and bytes removed.
func CleanStaleTemp(ctx context.Context, root string, maxAge time.Duration, now time.Time, maxEntries int) (files int, bytes int64, err error) {
	seen := 0
	cutoff := now.Add(-maxAge)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if p == root {
				return werr
			}
			return nil // unreadable subtree: clean what we can
		}
		if seen++; seen > maxEntries {
			return filepath.SkipAll
		}
		if seen%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.Type().IsRegular() || !strings.HasPrefix(d.Name(), TempPrefix) {
			return nil
		}
		fi, ierr := d.Info()
		if ierr != nil || !fi.ModTime().Before(cutoff) {
			return nil
		}
		if rerr := os.Remove(p); rerr == nil {
			files++
			bytes += fi.Size()
		}
		return nil
	})
	return files, bytes, err
}

// cleanTempAtStart runs CleanStaleTemp once over every configured root in
// the background (a large cache must not delay the listener).
func (f *Fetcher) cleanTempAtStart() {
	if f.opts.TempMaxAge < 0 {
		return
	}
	p := f.mirrors.Load()
	if p == nil {
		return
	}
	roots := map[string]string{}
	for _, m := range *p {
		roots[m.cfg.Root] = m.cfg.ID
	}
	f.cleanWG.Add(1)
	go func() {
		defer f.cleanWG.Done()
		for root, id := range roots {
			n, b, err := CleanStaleTemp(f.baseCtx, root, f.opts.TempMaxAge, time.Now(), tempCleanMaxEntries)
			switch {
			case err != nil && f.baseCtx.Err() == nil:
				f.log.Warn("stale temp file cleanup failed", "mirror", id, "root", root, "err", err)
			case n > 0:
				f.log.Info("removed stale partial downloads", "mirror", id, "root", root, "files", n, "bytes", b)
			}
		}
	}()
}
