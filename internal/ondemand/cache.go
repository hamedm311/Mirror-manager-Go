package ondemand

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// ScanLimits bound one cache scan.
type ScanLimits struct {
	MaxEntries int           // default 2,000,000 directory entries
	MaxTime    time.Duration // default 60 s
}

func (l *ScanLimits) defaults() {
	if l.MaxEntries <= 0 {
		l.MaxEntries = 2_000_000
	}
	if l.MaxTime <= 0 {
		l.MaxTime = time.Minute
	}
}

// ErrRootMissing is returned by ScanCache when the storage root does not
// exist (volume not mounted?): the previous numbers are kept.
var ErrRootMissing = errors.New("storage root missing")

// errLimit stops the walk.
var errLimit = errors.New("scan limit reached")

// ScanCache counts the cached regular files under root (symlinks are not
// followed, .od-tmp-* partial downloads are skipped) with their total size
// and oldest/newest mtime. complete is false when a limit stopped the walk
// (the numbers are then a lower bound).
func ScanCache(ctx context.Context, mirrorID, root string, lim ScanLimits, now func() time.Time) (c store.OndemandCache, complete bool, err error) {
	lim.defaults()
	if now == nil {
		now = time.Now
	}
	start := now()
	c.MirrorID = mirrorID
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return c, false, fmt.Errorf("cache scan %s: %w (%s)", mirrorID, ErrRootMissing, root)
	}
	deadline := time.Now().Add(lim.MaxTime)
	entries := 0
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil // unreadable subtree: skip
		}
		entries++
		if entries%1024 == 0 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if time.Now().After(deadline) {
				return errLimit
			}
		}
		if entries > lim.MaxEntries {
			return errLimit
		}
		if d.IsDir() || !d.Type().IsRegular() || strings.HasPrefix(d.Name(), fetcher.TempPrefix) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		c.Files++
		c.Bytes += fi.Size()
		mt := fi.ModTime().Unix()
		if c.OldestMtime == 0 || mt < c.OldestMtime {
			c.OldestMtime = mt
		}
		c.NewestMtime = max(c.NewestMtime, mt)
		return nil
	})
	complete = err == nil
	if errors.Is(err, errLimit) {
		err = nil
	}
	c.ScannedAt = now().Unix()
	c.ScanMs = now().Sub(start).Milliseconds()
	if err != nil {
		return c, false, fmt.Errorf("cache scan %s: %w", mirrorID, err)
	}
	return c, complete, nil
}

// ScanStalest scans the instant mirror whose cache row is oldest (never
// scanned first) and stores the result: one mirror per call, so the
// periodic job stays bounded. It returns the mirror scanned ("" = none
// configured).
func ScanStalest(ctx context.Context, st *store.Store, cfg *config.Config, lim ScanLimits, now func() time.Time) (string, error) {
	if len(cfg.OnDemand) == 0 {
		return "", nil
	}
	rows, err := st.ListOndemandCache(ctx)
	if err != nil {
		return "", err
	}
	scanned := map[string]int64{}
	for _, r := range rows {
		scanned[r.MirrorID] = r.ScannedAt
	}
	pick := -1
	for i, o := range cfg.OnDemand {
		at, ok := scanned[o.ID]
		if !ok {
			at = -1
		}
		if pick < 0 {
			pick = i
			continue
		}
		best, ok2 := scanned[cfg.OnDemand[pick].ID]
		if !ok2 {
			best = -1
		}
		if at < best {
			pick = i
		}
	}
	o := cfg.OnDemand[pick]
	return o.ID, ScanAndStore(ctx, st, o, lim, now)
}

// ScanAndStore scans one instant mirror and stores the result (used after a
// purge too, so the panel never shows stale numbers).
func ScanAndStore(ctx context.Context, st *store.Store, o config.OnDemand, lim ScanLimits, now func() time.Time) error {
	c, _, err := ScanCache(ctx, o.ID, o.Root, lim, now)
	if errors.Is(err, ErrRootMissing) {
		// Keep the last numbers but advance scanned_at, so one unmounted
		// root does not starve the other mirrors of ScanStalest.
		prev, perr := st.GetOndemandCache(ctx, o.ID)
		if perr != nil {
			prev = store.OndemandCache{MirrorID: o.ID}
		}
		prev.ScannedAt = c.ScannedAt
		if prev.ScannedAt == 0 {
			prev.ScannedAt = time.Now().Unix()
			if now != nil {
				prev.ScannedAt = now().Unix()
			}
		}
		if uerr := st.UpsertOndemandCache(ctx, prev); uerr != nil {
			return errors.Join(err, uerr)
		}
		return err
	}
	if err != nil {
		return err
	}
	return st.UpsertOndemandCache(ctx, c)
}
