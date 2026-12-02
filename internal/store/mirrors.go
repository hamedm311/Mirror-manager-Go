package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Health states.
const (
	HealthHealthy = "healthy"
	HealthLagging = "lagging"
	HealthStale   = "stale"
	HealthBroken  = "broken"
	HealthUnknown = "unknown"
)

// MirrorState is the runtime state of one configured mirror.
type MirrorState struct {
	MirrorID            string
	Paused              bool
	Health              string
	HealthDetail        string
	LastAttemptAt       int64
	LastSuccessAt       int64
	LastChangeAt        int64
	LastCheckAt         int64
	ConsecutiveFailures int
	SizeBytes           *int64
	SizeFiles           *int64
	NextRunAt           int64
}

const mirrorStateCols = `mirror_id, paused, health, health_detail, last_attempt_at, last_success_at,
	last_change_at, last_check_at, consecutive_failures, size_bytes, size_files, next_run_at`

func scanMirrorState(sc rowScanner) (MirrorState, error) {
	var (
		m                                     MirrorState
		paused                                int
		attempt, success, change, check, next sql.NullInt64
		sizeB, sizeF                          sql.NullInt64
	)
	if err := sc.Scan(&m.MirrorID, &paused, &m.Health, &m.HealthDetail, &attempt, &success, &change,
		&check, &m.ConsecutiveFailures, &sizeB, &sizeF, &next); err != nil {
		return MirrorState{}, err
	}
	m.Paused = paused != 0
	m.LastAttemptAt, m.LastSuccessAt, m.LastChangeAt = ni64(attempt), ni64(success), ni64(change)
	m.LastCheckAt, m.NextRunAt = ni64(check), ni64(next)
	m.SizeBytes, m.SizeFiles = pi64(sizeB), pi64(sizeF)
	return m, nil
}

// EnsureMirrorState creates default rows for the given mirror ids (no-op for existing).
func (s *Store) EnsureMirrorState(ctx context.Context, ids ...string) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mirror_state (mirror_id) VALUES (?)`, id); err != nil {
				return fmt.Errorf("%s: %w", id, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("store: ensure mirror state: %w", err)
	}
	return nil
}

// GetMirrorState returns one mirror's state.
func (s *Store) GetMirrorState(ctx context.Context, id string) (MirrorState, error) {
	m, err := scanMirrorState(s.db.QueryRowContext(ctx, `SELECT `+mirrorStateCols+` FROM mirror_state WHERE mirror_id=?`, id))
	if err != nil {
		return MirrorState{}, errNoRows("mirror state "+id, err)
	}
	return m, nil
}

// ListMirrorStates returns all mirror states ordered by id.
func (s *Store) ListMirrorStates(ctx context.Context) ([]MirrorState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+mirrorStateCols+` FROM mirror_state ORDER BY mirror_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list mirror states: %w", err)
	}
	defer rows.Close()
	var out []MirrorState
	for rows.Next() {
		m, err := scanMirrorState(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list mirror states: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetPaused sets the operator pause toggle (creating the row if needed).
func (s *Store) SetPaused(ctx context.Context, id string, paused bool) error {
	_, err := s.exec(ctx, `INSERT INTO mirror_state (mirror_id, paused) VALUES (?,?)
		ON CONFLICT(mirror_id) DO UPDATE SET paused=excluded.paused`, id, boolInt(paused))
	if err != nil {
		return fmt.Errorf("store: set paused %s: %w", id, err)
	}
	return nil
}

// UpdateHealth stores the latest health verdict of a mirror.
func (s *Store) UpdateHealth(ctx context.Context, id, health, detail string, checkedAt int64) error {
	_, err := s.exec(ctx, `INSERT INTO mirror_state (mirror_id, health, health_detail, last_check_at) VALUES (?,?,?,?)
		ON CONFLICT(mirror_id) DO UPDATE SET health=excluded.health, health_detail=excluded.health_detail,
		last_check_at=excluded.last_check_at`, id, health, detail, nz(checkedAt))
	if err != nil {
		return fmt.Errorf("store: update health %s: %w", id, err)
	}
	return nil
}

// SetNextRun stores the scheduler's next planned fire time (0 = none).
func (s *Store) SetNextRun(ctx context.Context, id string, at int64) error {
	_, err := s.exec(ctx, `INSERT INTO mirror_state (mirror_id, next_run_at) VALUES (?,?)
		ON CONFLICT(mirror_id) DO UPDATE SET next_run_at=excluded.next_run_at`, id, nz(at))
	if err != nil {
		return fmt.Errorf("store: set next run %s: %w", id, err)
	}
	return nil
}

// RunOutcome updates mirror counters after a finished run.
type RunOutcome struct {
	At        int64 // finish time
	Success   bool  // success, no_change or warn
	Changed   bool  // files transferred or deleted
	SizeBytes *int64
	SizeFiles *int64
}

// RecordRunOutcome updates last_attempt_at and, on success, last_success_at,
// last_change_at (when Changed) and resets consecutive_failures; on failure it
// increments consecutive_failures. Size columns are updated when non-nil.
func (s *Store) RecordRunOutcome(ctx context.Context, id string, o RunOutcome) error {
	var change any
	if o.Success && o.Changed {
		change = o.At
	}
	q := `UPDATE mirror_state SET last_attempt_at=?,
		consecutive_failures = CASE WHEN ? THEN 0 ELSE consecutive_failures+1 END,
		last_success_at = CASE WHEN ? THEN ? ELSE last_success_at END,
		last_change_at = COALESCE(?, last_change_at),
		size_bytes = COALESCE(?, size_bytes), size_files = COALESCE(?, size_files)
		WHERE mirror_id=?`
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO mirror_state (mirror_id) VALUES (?)`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, q, o.At, o.Success, o.Success, o.At, change, nptr(o.SizeBytes), nptr(o.SizeFiles), id)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: record outcome %s: %w", id, err)
	}
	return nil
}

// HealthCheck is one row of health_checks.
type HealthCheck struct {
	ID            int64
	MirrorID      string
	TS            int64
	State         string
	LocalMtime    int64 // 0 = unknown
	UpstreamMtime int64 // 0 = unknown
	Detail        string
}

// InsertHealthCheck records one health check result.
func (s *Store) InsertHealthCheck(ctx context.Context, h HealthCheck) (int64, error) {
	res, err := s.exec(ctx, `INSERT INTO health_checks (mirror_id, ts, state, local_mtime, upstream_mtime, detail)
		VALUES (?,?,?,?,?,?)`, h.MirrorID, h.TS, h.State, nz(h.LocalMtime), nz(h.UpstreamMtime), h.Detail)
	if err != nil {
		return 0, fmt.Errorf("store: insert health check %s: %w", h.MirrorID, err)
	}
	return res.LastInsertId()
}

// RecordHealthCheck inserts a health_checks row and stores the same verdict
// in mirror_state in one transaction, so readers (panel, status) never see a
// check in the history that the current state does not reflect yet.
func (s *Store) RecordHealthCheck(ctx context.Context, h HealthCheck) (int64, error) {
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO health_checks (mirror_id, ts, state, local_mtime, upstream_mtime, detail)
			VALUES (?,?,?,?,?,?)`, h.MirrorID, h.TS, h.State, nz(h.LocalMtime), nz(h.UpstreamMtime), h.Detail)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO mirror_state (mirror_id, health, health_detail, last_check_at) VALUES (?,?,?,?)
			ON CONFLICT(mirror_id) DO UPDATE SET health=excluded.health, health_detail=excluded.health_detail,
			last_check_at=excluded.last_check_at`, h.MirrorID, h.State, h.Detail, nz(h.TS))
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("store: record health check %s: %w", h.MirrorID, err)
	}
	return id, nil
}

// ListHealthChecks returns a mirror's checks newest first.
func (s *Store) ListHealthChecks(ctx context.Context, mirrorID string, limit int) ([]HealthCheck, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, mirror_id, ts, state, local_mtime, upstream_mtime, detail
		FROM health_checks WHERE mirror_id=? ORDER BY ts DESC, id DESC LIMIT ?`, mirrorID, clampLimit(limit, 50, 1000))
	if err != nil {
		return nil, fmt.Errorf("store: list health checks %s: %w", mirrorID, err)
	}
	defer rows.Close()
	var out []HealthCheck
	for rows.Next() {
		var (
			h      HealthCheck
			lm, um sql.NullInt64
		)
		if err := rows.Scan(&h.ID, &h.MirrorID, &h.TS, &h.State, &lm, &um, &h.Detail); err != nil {
			return nil, fmt.Errorf("store: list health checks %s: %w", mirrorID, err)
		}
		h.LocalMtime, h.UpstreamMtime = ni64(lm), ni64(um)
		out = append(out, h)
	}
	return out, rows.Err()
}
