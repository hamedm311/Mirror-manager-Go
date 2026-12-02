package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func isNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// retentionBatch is the number of rows deleted per statement so the agent never
// holds the write lock for long.
const retentionBatch = 5000

// Cutoffs are unix times; rows older than a cutoff are deleted. A zero cutoff
// leaves that table alone.
type Cutoffs struct {
	Runs          int64 // finished runs with finished_at (or queued_at) < cutoff; events cascade
	HealthChecks  int64
	VolumeSamples int64
	Notifications int64
	AuditLog      int64
	LoginAttempts int64
	OndemandStats int64 // hour < cutoff
}

// RetentionResult counts deleted rows per table.
type RetentionResult map[string]int64

// Retention deletes old rows in batches of retentionBatch, each batch in its
// own transaction. Active (queued/running) runs are never deleted.
func (s *Store) Retention(ctx context.Context, c Cutoffs) (RetentionResult, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	jobs := []struct {
		table, where string
		cutoff       int64
	}{
		{"runs", "state NOT IN ('queued','running') AND COALESCE(finished_at, queued_at) < ?", c.Runs},
		{"health_checks", "ts < ?", c.HealthChecks},
		{"volume_samples", "ts < ?", c.VolumeSamples},
		{"notifications", "ts < ?", c.Notifications},
		{"audit_log", "ts < ?", c.AuditLog},
		{"login_attempts", "ts < ?", c.LoginAttempts},
		{"ondemand_stats_hourly", "hour < ?", c.OndemandStats},
	}
	out := RetentionResult{}
	for _, j := range jobs {
		if j.cutoff <= 0 {
			continue
		}
		q := fmt.Sprintf(`DELETE FROM %s WHERE rowid IN (SELECT rowid FROM %s WHERE %s LIMIT %d)`,
			j.table, j.table, j.where, retentionBatch)
		for {
			if err := ctx.Err(); err != nil {
				return out, fmt.Errorf("store: retention %s: %w", j.table, err)
			}
			res, err := s.db.ExecContext(ctx, q, j.cutoff)
			if err != nil {
				return out, fmt.Errorf("store: retention %s: %w", j.table, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return out, fmt.Errorf("store: retention %s: %w", j.table, err)
			}
			out[j.table] += n
			if n < retentionBatch {
				break
			}
		}
	}
	return out, nil
}

// BackupFileMode is the mode of files written by Backup.
const BackupFileMode os.FileMode = 0o600

// Backup writes a consistent, compacted copy of the database to destPath via
// VACUUM INTO. destPath must not exist; its parent directory is created (0750).
func (s *Store) Backup(ctx context.Context, destPath string) error {
	abs, err := filepath.Abs(destPath)
	if err != nil {
		return fmt.Errorf("store: backup: %w", err)
	}
	if _, err := os.Lstat(abs); err == nil {
		return fmt.Errorf("store: backup: %s: %w", abs, os.ErrExist)
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return fmt.Errorf("store: backup: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, abs); err != nil {
		return fmt.Errorf("store: backup to %s: %w", abs, err)
	}
	// Backups hold the same secrets as the live DB and are only for root.
	if err := os.Chmod(abs, BackupFileMode); err != nil {
		return fmt.Errorf("store: backup: chmod %s: %w", abs, err)
	}
	return nil
}
