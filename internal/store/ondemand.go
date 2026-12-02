package store

import (
	"context"
	"database/sql"
	"fmt"
)

// OndemandStats is one hourly bucket of instant-mirror statistics. Used both
// as a stored row and as a delta for AddOndemandStats.
type OndemandStats struct {
	MirrorID    string
	Hour        int64 // unix seconds, start of the hour UTC (HourOf)
	Hits        int64
	Misses      int64
	BytesServed int64
	FetchOK     int64
	FetchFail   int64
	FetchBytes  int64
	FetchMsSum  int64
	FetchMsMax  int64 // merged with max(), not added
	StaleServed int64
	Revalidated int64 // 304 revalidations (the old stats.py meaning)
	Status2xx   int64 // access-log answers by status class
	Status3xx   int64
	Status4xx   int64
	Status5xx   int64
}

// HourOf truncates a unix time to the start of its UTC hour.
func HourOf(ts int64) int64 { return ts - ((ts%3600)+3600)%3600 }

const addStatsSQL = `INSERT INTO ondemand_stats_hourly (mirror_id, hour, hits, misses, bytes_served, fetch_ok,
	fetch_fail, fetch_bytes, fetch_ms_sum, fetch_ms_max, stale_served, revalidated,
	status_2xx, status_3xx, status_4xx, status_5xx) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(mirror_id, hour) DO UPDATE SET hits=hits+excluded.hits, misses=misses+excluded.misses,
	bytes_served=bytes_served+excluded.bytes_served, fetch_ok=fetch_ok+excluded.fetch_ok,
	fetch_fail=fetch_fail+excluded.fetch_fail, fetch_bytes=fetch_bytes+excluded.fetch_bytes,
	fetch_ms_sum=fetch_ms_sum+excluded.fetch_ms_sum, fetch_ms_max=max(fetch_ms_max, excluded.fetch_ms_max),
	stale_served=stale_served+excluded.stale_served, revalidated=revalidated+excluded.revalidated,
	status_2xx=status_2xx+excluded.status_2xx, status_3xx=status_3xx+excluded.status_3xx,
	status_4xx=status_4xx+excluded.status_4xx, status_5xx=status_5xx+excluded.status_5xx`

func addStats(ctx context.Context, tx *sql.Tx, d OndemandStats) error {
	_, err := tx.ExecContext(ctx, addStatsSQL, d.MirrorID, HourOf(d.Hour), d.Hits, d.Misses, d.BytesServed,
		d.FetchOK, d.FetchFail, d.FetchBytes, d.FetchMsSum, d.FetchMsMax, d.StaleServed, d.Revalidated,
		d.Status2xx, d.Status3xx, d.Status4xx, d.Status5xx)
	if err != nil {
		return fmt.Errorf("add stats %s@%d: %w", d.MirrorID, d.Hour, err)
	}
	return nil
}

// AddOndemandStats adds the deltas to their hourly buckets (Hour is truncated).
func (s *Store) AddOndemandStats(ctx context.Context, deltas ...OndemandStats) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, d := range deltas {
			if err := addStats(ctx, tx, d); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// IngestOndemand adds stats deltas and advances the log cursor in one
// transaction, so a crash never double-counts or loses a chunk of a log.
func (s *Store) IngestOndemand(ctx context.Context, cur LogCursor, deltas []OndemandStats) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, d := range deltas {
			if err := addStats(ctx, tx, d); err != nil {
				return err
			}
		}
		return setCursor(ctx, tx, cur)
	})
	if err != nil {
		return fmt.Errorf("store: ingest %s: %w", cur.File, err)
	}
	return nil
}

// ListOndemandStats returns the hourly buckets of a mirror (all mirrors when
// mirrorID is empty) with hour >= since, ordered by hour then mirror.
func (s *Store) ListOndemandStats(ctx context.Context, mirrorID string, since int64) ([]OndemandStats, error) {
	q, args := `SELECT mirror_id, hour, hits, misses, bytes_served, fetch_ok, fetch_fail, fetch_bytes,
		fetch_ms_sum, fetch_ms_max, stale_served, revalidated, status_2xx, status_3xx, status_4xx, status_5xx
		FROM ondemand_stats_hourly WHERE hour>=?`, []any{since}
	if mirrorID != "" {
		q, args = q+` AND mirror_id=?`, append(args, mirrorID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY hour, mirror_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list ondemand stats: %w", err)
	}
	defer rows.Close()
	var out []OndemandStats
	for rows.Next() {
		var d OndemandStats
		if err := rows.Scan(&d.MirrorID, &d.Hour, &d.Hits, &d.Misses, &d.BytesServed, &d.FetchOK, &d.FetchFail,
			&d.FetchBytes, &d.FetchMsSum, &d.FetchMsMax, &d.StaleServed, &d.Revalidated,
			&d.Status2xx, &d.Status3xx, &d.Status4xx, &d.Status5xx); err != nil {
			return nil, fmt.Errorf("store: list ondemand stats: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// OndemandCache is the last cache-size scan of an instant mirror.
type OndemandCache struct {
	MirrorID    string
	Files       int64
	Bytes       int64
	OldestMtime int64 // 0 = unknown/empty
	NewestMtime int64
	ScannedAt   int64
	ScanMs      int64
}

const cacheCols = `mirror_id, files, bytes, oldest_mtime, newest_mtime, scanned_at, scan_ms`

// UpsertOndemandCache stores a cache scan result.
func (s *Store) UpsertOndemandCache(ctx context.Context, c OndemandCache) error {
	_, err := s.exec(ctx, `INSERT INTO ondemand_cache (`+cacheCols+`) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(mirror_id) DO UPDATE SET files=excluded.files, bytes=excluded.bytes,
		oldest_mtime=excluded.oldest_mtime, newest_mtime=excluded.newest_mtime, scanned_at=excluded.scanned_at,
		scan_ms=excluded.scan_ms`, c.MirrorID, c.Files, c.Bytes, nz(c.OldestMtime), nz(c.NewestMtime), nz(c.ScannedAt), c.ScanMs)
	if err != nil {
		return fmt.Errorf("store: upsert ondemand cache %s: %w", c.MirrorID, err)
	}
	return nil
}

func scanCache(sc rowScanner) (OndemandCache, error) {
	var (
		c                         OndemandCache
		oldest, newest, at, scanM sql.NullInt64
	)
	if err := sc.Scan(&c.MirrorID, &c.Files, &c.Bytes, &oldest, &newest, &at, &scanM); err != nil {
		return OndemandCache{}, err
	}
	c.OldestMtime, c.NewestMtime, c.ScannedAt, c.ScanMs = ni64(oldest), ni64(newest), ni64(at), ni64(scanM)
	return c, nil
}

// GetOndemandCache returns the cache row of a mirror.
func (s *Store) GetOndemandCache(ctx context.Context, mirrorID string) (OndemandCache, error) {
	c, err := scanCache(s.db.QueryRowContext(ctx, `SELECT `+cacheCols+` FROM ondemand_cache WHERE mirror_id=?`, mirrorID))
	if err != nil {
		return OndemandCache{}, errNoRows("ondemand cache "+mirrorID, err)
	}
	return c, nil
}

// ListOndemandCache returns all cache rows ordered by mirror id.
func (s *Store) ListOndemandCache(ctx context.Context) ([]OndemandCache, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cacheCols+` FROM ondemand_cache ORDER BY mirror_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list ondemand cache: %w", err)
	}
	defer rows.Close()
	var out []OndemandCache
	for rows.Next() {
		c, err := scanCache(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list ondemand cache: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// LogCursor is the incremental read position in a log file. Partial holds an
// incomplete trailing line carried over to the next read.
type LogCursor struct {
	File    string
	Inode   uint64
	Offset  int64
	Partial string
}

// GetLogCursor returns the cursor of file, or ErrNotFound.
func (s *Store) GetLogCursor(ctx context.Context, file string) (LogCursor, error) {
	var (
		c     LogCursor
		inode int64
	)
	err := s.db.QueryRowContext(ctx, `SELECT file, inode, offset, partial FROM log_cursors WHERE file=?`, file).
		Scan(&c.File, &inode, &c.Offset, &c.Partial)
	if err != nil {
		return LogCursor{}, errNoRows("log cursor "+file, err)
	}
	c.Inode = uint64(inode)
	return c, nil
}

func setCursor(ctx context.Context, tx *sql.Tx, c LogCursor) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO log_cursors (file, inode, offset, partial) VALUES (?,?,?,?)
		ON CONFLICT(file) DO UPDATE SET inode=excluded.inode, offset=excluded.offset, partial=excluded.partial`,
		c.File, int64(c.Inode), c.Offset, c.Partial)
	if err != nil {
		return fmt.Errorf("set log cursor %s: %w", c.File, err)
	}
	return nil
}

// SetLogCursor stores a cursor.
func (s *Store) SetLogCursor(ctx context.Context, c LogCursor) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error { return setCursor(ctx, tx, c) })
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}
