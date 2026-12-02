package store

import (
	"context"
	"fmt"
)

// RunEvent is one line of a run's event history (shown above the raw log).
type RunEvent struct {
	ID      int64
	RunID   int64
	TS      int64
	Level   string // info|warn|error
	Message string
}

// AddRunEvent appends an event to a run.
func (s *Store) AddRunEvent(ctx context.Context, runID, ts int64, level, message string) (int64, error) {
	res, err := s.exec(ctx, `INSERT INTO run_events (run_id, ts, level, message) VALUES (?,?,?,?)`,
		runID, ts, level, message)
	if err != nil {
		return 0, fmt.Errorf("store: add event to run %d: %w", runID, err)
	}
	return res.LastInsertId()
}

// ListRunEvents returns a run's events oldest first.
func (s *Store) ListRunEvents(ctx context.Context, runID int64) ([]RunEvent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, ts, level, message FROM run_events
		WHERE run_id=? ORDER BY ts, id`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list events of run %d: %w", runID, err)
	}
	defer rows.Close()
	var out []RunEvent
	for rows.Next() {
		var e RunEvent
		if err := rows.Scan(&e.ID, &e.RunID, &e.TS, &e.Level, &e.Message); err != nil {
			return nil, fmt.Errorf("store: list events of run %d: %w", runID, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
