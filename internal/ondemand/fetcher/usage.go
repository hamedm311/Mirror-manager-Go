package fetcher

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
)

// usage counts the bytes stored under one mirror root. It is initialised by
// scanning the root (only when a cache budget is configured), updated on
// every write and purge so the budget check never walks the tree in the
// request path, and resynchronised by the periodic rescan (Options.
// RescanInterval) so files removed or added behind the fetcher's back (an
// operator's rm, a restore) are picked up.
//
// inflight is the part of used held by downloads that are not yet
// published; a rescan only sees published files, so it keeps those bytes.
type usage struct {
	mu       sync.Mutex
	used     int64
	inflight int64
	scanned  bool
}

// scanRoot sums the sizes of the regular files under root, skipping temp files
// and never following symlinks.
func scanRoot(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil // unreadable subtree: count what we can
		}
		if !d.Type().IsRegular() || strings.HasPrefix(d.Name(), TempPrefix) {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("scan %s: %w", root, err)
	}
	return total, nil
}

// setScanned replaces the counter with a scan result (published files)
// plus the bytes reserved by downloads in flight, whose release or commit
// will later adjust it again.
func (u *usage) setScanned(n int64) {
	u.mu.Lock()
	u.used, u.scanned = n+u.inflight, true
	u.mu.Unlock()
}

func (u *usage) get() int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.used
}

// sub removes n bytes (purge, replaced file); the counter never goes negative.
func (u *usage) sub(n int64) {
	u.mu.Lock()
	u.used = max(0, u.used-n)
	u.mu.Unlock()
}

// reservation holds bytes counted against the budget for one download.
type reservation struct {
	u      *usage
	budget int64 // bytes; 0 = unlimited
	slack  int64 // size of the file being replaced (it is already counted)
	held   int64
	done   bool
}

func (u *usage) reserve(budget, slack int64) *reservation {
	return &reservation{u: u, budget: budget, slack: slack}
}

// add counts n more bytes; false (nothing counted) if that exceeds the budget.
// Replacing a file only needs room for the growth: used+n ≤ budget+slack.
func (r *reservation) add(n int64) bool {
	r.u.mu.Lock()
	defer r.u.mu.Unlock()
	if r.budget > 0 && r.u.used+n > r.budget+r.slack {
		return false
	}
	r.u.used += n
	r.u.inflight += n
	r.held += n
	return true
}

// commit keeps the reserved bytes (now a published file) and removes
// replaced bytes (the old file).
func (r *reservation) commit(replaced int64) {
	r.u.mu.Lock()
	defer r.u.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.u.inflight -= r.held
	r.u.used = max(0, r.u.used-replaced)
}

// release gives back the reserved bytes unless committed.
func (r *reservation) release() {
	r.u.mu.Lock()
	defer r.u.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	r.u.inflight -= r.held
	r.u.used = max(0, r.u.used-r.held)
}
