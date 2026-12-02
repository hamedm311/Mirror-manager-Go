package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Run states.
const (
	StateQueued      = "queued"
	StateRunning     = "running"
	StateSuccess     = "success"
	StateNoChange    = "no_change"
	StateWarn        = "warn"
	StateFailed      = "failed"
	StateInterrupted = "interrupted"
	StateCancelled   = "cancelled"
	StateShadow      = "shadow"
)

// Run triggers.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
	TriggerRetry    = "retry"
	TriggerShadow   = "shadow"
)

// IsTerminal reports whether state is a finished run state accepted by Finish.
func IsTerminal(state string) bool {
	switch state {
	case StateSuccess, StateNoChange, StateWarn, StateFailed, StateInterrupted, StateCancelled:
		return true
	}
	return false
}

// Run is one row of the runs table.
type Run struct {
	ID               int64
	MirrorID         string
	Trigger          string
	State            string
	Attempt          int
	Priority         int
	Upstream         string
	QueuedAt         int64
	NotBefore        int64
	StartedAt        int64 // 0 = not started
	FinishedAt       int64 // 0 = not finished
	PID              int   // 0 = unknown
	BootID           string
	ExitCode         *int64
	BytesTransferred *int64
	FilesTransferred *int64
	FilesDeleted     *int64
	TotalSize        *int64
	TotalFiles       *int64
	Error            string
	LogPath          string
	RequestedBy      string
	StopRequested    bool
}

// NewRun describes a run to enqueue.
type NewRun struct {
	MirrorID    string
	Trigger     string // schedule|manual|retry|shadow
	Attempt     int    // default 1
	Priority    int    // lower first; caller passes config priority
	Upstream    string
	QueuedAt    int64
	NotBefore   int64 // earliest start; 0 = immediately
	RequestedBy string
}

// RunResult is the outcome written by Finish.
type RunResult struct {
	State            string // terminal state
	FinishedAt       int64
	ExitCode         *int64
	BytesTransferred *int64
	FilesTransferred *int64
	FilesDeleted     *int64
	TotalSize        *int64
	TotalFiles       *int64
	Error            string
}

const runCols = `id, mirror_id, trigger, state, attempt, priority, upstream, queued_at, not_before,
	started_at, finished_at, pid, boot_id, exit_code, bytes_transferred, files_transferred,
	files_deleted, total_size, total_files, error, log_path, requested_by, stop_requested`

type rowScanner interface{ Scan(dest ...any) error }

func scanRun(sc rowScanner) (Run, error) {
	var (
		r                                           Run
		started, finished, pid                      sql.NullInt64
		boot                                        sql.NullString
		exit, bytesT, filesT, filesD, tsize, tfiles sql.NullInt64
		stop                                        int
	)
	err := sc.Scan(&r.ID, &r.MirrorID, &r.Trigger, &r.State, &r.Attempt, &r.Priority, &r.Upstream,
		&r.QueuedAt, &r.NotBefore, &started, &finished, &pid, &boot, &exit, &bytesT, &filesT,
		&filesD, &tsize, &tfiles, &r.Error, &r.LogPath, &r.RequestedBy, &stop)
	if err != nil {
		return Run{}, err
	}
	r.StartedAt, r.FinishedAt, r.PID = ni64(started), ni64(finished), int(ni64(pid))
	r.BootID = boot.String
	r.ExitCode, r.BytesTransferred, r.FilesTransferred = pi64(exit), pi64(bytesT), pi64(filesT)
	r.FilesDeleted, r.TotalSize, r.TotalFiles = pi64(filesD), pi64(tsize), pi64(tfiles)
	r.StopRequested = stop != 0
	return r, nil
}

func scanRuns(rows *sql.Rows) ([]Run, error) {
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Enqueue inserts a queued run (or a finished "shadow" row when Trigger is
// shadow) and returns its id. A second active (queued|running) run for the same
// mirror fails with ErrAlreadyActive.
func (s *Store) Enqueue(ctx context.Context, n NewRun) (int64, error) {
	if n.MirrorID == "" || n.QueuedAt == 0 {
		return 0, fmt.Errorf("store: enqueue: mirror id and queued_at are required")
	}
	if n.Attempt <= 0 {
		n.Attempt = 1
	}
	state := StateQueued
	var finished any
	if n.Trigger == TriggerShadow {
		state, finished = StateShadow, n.QueuedAt
	}
	res, err := s.exec(ctx, `INSERT INTO runs (mirror_id, trigger, state, attempt, priority, upstream,
		queued_at, not_before, finished_at, requested_by) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		n.MirrorID, n.Trigger, state, n.Attempt, n.Priority, n.Upstream, n.QueuedAt, n.NotBefore,
		finished, n.RequestedBy)
	if err != nil {
		if isUnique(err) {
			return 0, fmt.Errorf("store: enqueue %s: %w", n.MirrorID, ErrAlreadyActive)
		}
		return 0, fmt.Errorf("store: enqueue %s: %w", n.MirrorID, err)
	}
	return res.LastInsertId()
}

// ClaimNext picks the first queued run whose not_before <= now, ordered by
// priority, queued_at, id, for which accept returns true (nil accepts all),
// and moves it to running with started_at = now, all in one transaction.
// accept typically tries the in-process limiter; if it returns true the caller
// owns whatever accept acquired. found is false when nothing was claimed.
func (s *Store) ClaimNext(ctx context.Context, now int64, accept func(Run) bool) (run Run, found bool, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+runCols+` FROM runs
			WHERE state = 'queued' AND not_before <= ? ORDER BY priority, queued_at, id`, now)
		if err != nil {
			return err
		}
		cands, err := scanRuns(rows)
		if err != nil {
			return err
		}
		for _, c := range cands {
			if accept != nil && !accept(c) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET state='running', started_at=? WHERE id=?`, now, c.ID); err != nil {
				return err
			}
			c.State, c.StartedAt = StateRunning, now
			run, found = c, true
			return nil
		}
		return nil
	})
	if err != nil {
		return Run{}, false, fmt.Errorf("store: claim next: %w", err)
	}
	return run, found, nil
}

// MarkRunning records the process details of a claimed (running) run.
func (s *Store) MarkRunning(ctx context.Context, id int64, pid int, bootID, upstream, logPath string) error {
	return s.execOne(ctx, fmt.Sprintf("mark run %d running", id),
		`UPDATE runs SET pid=?, boot_id=?, upstream=?, log_path=? WHERE id=? AND state='running'`,
		nz(pid), bootID, upstream, logPath, id)
}

// Finish moves a queued or running run to a terminal state. A run already
// finished yields ErrInvalidState.
func (s *Store) Finish(ctx context.Context, id int64, r RunResult) error {
	if !IsTerminal(r.State) {
		return fmt.Errorf("store: finish run %d: %q is not terminal: %w", id, r.State, ErrInvalidState)
	}
	res, err := s.exec(ctx, `UPDATE runs SET state=?, finished_at=?, exit_code=?, bytes_transferred=?,
		files_transferred=?, files_deleted=?, total_size=?, total_files=?, error=?
		WHERE id=? AND state IN ('queued','running')`,
		r.State, r.FinishedAt, nptr(r.ExitCode), nptr(r.BytesTransferred), nptr(r.FilesTransferred),
		nptr(r.FilesDeleted), nptr(r.TotalSize), nptr(r.TotalFiles), r.Error, id)
	if err != nil {
		return fmt.Errorf("store: finish run %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, gerr := s.GetRun(ctx, id); gerr != nil {
			return fmt.Errorf("store: finish run %d: %w", id, gerr)
		}
		return fmt.Errorf("store: finish run %d: not active: %w", id, ErrInvalidState)
	}
	return nil
}

// RequestStop cancels a queued run (state cancelled) or flags a running run
// with stop_requested=1. It returns the run after the change. Stopping a
// finished run yields ErrInvalidState.
func (s *Store) RequestStop(ctx context.Context, id int64, now int64) (Run, error) {
	var out Run
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		r, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=?`, id))
		if err != nil {
			return errNoRows(fmt.Sprintf("get run %d", id), err)
		}
		switch r.State {
		case StateQueued:
			_, err = tx.ExecContext(ctx, `UPDATE runs SET state='cancelled', finished_at=?, stop_requested=1 WHERE id=?`, now, id)
			r.State, r.FinishedAt = StateCancelled, now
		case StateRunning:
			_, err = tx.ExecContext(ctx, `UPDATE runs SET stop_requested=1 WHERE id=?`, id)
		default:
			return fmt.Errorf("run %d is %s: %w", id, r.State, ErrInvalidState)
		}
		r.StopRequested = true
		out = r
		return err
	})
	if err != nil {
		return Run{}, fmt.Errorf("store: request stop: %w", err)
	}
	return out, nil
}

// GetRun returns one run by id.
func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=?`, id))
	if err != nil {
		return Run{}, errNoRows(fmt.Sprintf("get run %d", id), err)
	}
	return r, nil
}

// ActiveRun returns the queued or running run of a mirror, if any.
func (s *Store) ActiveRun(ctx context.Context, mirrorID string) (Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs
		WHERE mirror_id=? AND state IN ('queued','running')`, mirrorID))
	if err != nil {
		return Run{}, errNoRows("active run of "+mirrorID, err)
	}
	return r, nil
}

// ListActive returns all queued and running runs in claim order (running first).
func (s *Store) ListActive(ctx context.Context) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE state IN ('queued','running')
		ORDER BY state='queued', priority, queued_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list active runs: %w", err)
	}
	out, err := scanRuns(rows)
	if err != nil {
		return nil, fmt.Errorf("store: list active runs: %w", err)
	}
	return out, nil
}

// RunFilter selects runs for ListRecent. Zero fields do not filter.
type RunFilter struct {
	MirrorID string
	States   []string
	BeforeID int64 // keyset paging: only ids < BeforeID
	Limit    int   // default 50, max 1000
}

// ListRecent returns runs newest first (by id).
func (s *Store) ListRecent(ctx context.Context, f RunFilter) ([]Run, error) {
	var (
		where []string
		args  []any
	)
	if f.MirrorID != "" {
		where, args = append(where, "mirror_id=?"), append(args, f.MirrorID)
	}
	if len(f.States) > 0 {
		where = append(where, "state IN (?"+strings.Repeat(",?", len(f.States)-1)+")")
		for _, st := range f.States {
			args = append(args, st)
		}
	}
	if f.BeforeID > 0 {
		where, args = append(where, "id<?"), append(args, f.BeforeID)
	}
	q := `SELECT ` + runCols + ` FROM runs`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, clampLimit(f.Limit, 50, 1000))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	out, err := scanRuns(rows)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	return out, nil
}

// LastFinished returns the newest finished (terminal) run of a mirror.
func (s *Store) LastFinished(ctx context.Context, mirrorID string) (Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs
		WHERE mirror_id=? AND state IN ('success','no_change','warn','failed','interrupted','cancelled')
		ORDER BY finished_at DESC, id DESC LIMIT 1`, mirrorID))
	if err != nil {
		return Run{}, errNoRows("last finished run of "+mirrorID, err)
	}
	return r, nil
}

// RecoverInterrupted is called once at agent start. Every running run whose
// boot_id differs from bootID, has no pid, or whose pid isAlive reports dead
// becomes interrupted (finished_at = now). Running runs whose process is still
// alive in this boot are returned in alive so the agent can decide what to do
// with them (they are left untouched).
func (s *Store) RecoverInterrupted(ctx context.Context, bootID string, now int64, isAlive func(pid int) bool) (interrupted []int64, alive []Run, err error) {
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE state='running' ORDER BY id`)
		if err != nil {
			return err
		}
		running, err := scanRuns(rows)
		if err != nil {
			return err
		}
		for _, r := range running {
			if r.BootID == bootID && r.PID > 0 && isAlive != nil && isAlive(r.PID) {
				alive = append(alive, r)
				continue
			}
			reason := "agent restarted: process gone"
			if r.BootID != bootID && r.BootID != "" {
				reason = "agent restarted: host rebooted"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET state='interrupted', finished_at=?,
				error=CASE WHEN error='' THEN ? ELSE error END WHERE id=?`, now, reason, r.ID); err != nil {
				return err
			}
			interrupted = append(interrupted, r.ID)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("store: recover interrupted runs: %w", err)
	}
	return interrupted, alive, nil
}

// ListQueuedBetween returns the runs queued in [from, to) (unix seconds)
// with one of the given triggers (all when empty), oldest first. The
// migration shadow report uses it to read the shadow decisions.
func (s *Store) ListQueuedBetween(ctx context.Context, from, to int64, triggers ...string) ([]Run, error) {
	q := `SELECT ` + runCols + ` FROM runs WHERE queued_at >= ? AND queued_at < ?`
	args := []any{from, to}
	if len(triggers) > 0 {
		q += " AND trigger IN (?" + strings.Repeat(",?", len(triggers)-1) + ")"
		for _, t := range triggers {
			args = append(args, t)
		}
	}
	rows, err := s.db.QueryContext(ctx, q+" ORDER BY queued_at, id", args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs between: %w", err)
	}
	out, err := scanRuns(rows)
	if err != nil {
		return nil, fmt.Errorf("store: list runs between: %w", err)
	}
	return out, nil
}
