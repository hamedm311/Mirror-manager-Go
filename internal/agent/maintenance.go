package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

// Maintenance schedule and fixed retentions not configurable in mirrord.yaml
// (ARCHITECTURE.md §3).
const (
	MaintenanceHour   = 3
	MaintenanceMinute = 30

	RetainNotifications = 90 * 24 * time.Hour
	RetainAuditLog      = 2 * 365 * 24 * time.Hour
	RetainLoginAttempts = 24 * time.Hour
	RetainOndemandStats = 2 * 365 * 24 * time.Hour
	SessionIdle         = 30 * time.Minute
	SessionLifetime     = 12 * time.Hour

	kvMaintenanceDay = "maintenance.last_day"
)

var (
	backupNameRe = regexp.MustCompile(`^mirrord-[0-9]{8}\.db$`)
	runLogNameRe = regexp.MustCompile(`^run-[0-9]+\.log$`)
)

// BackupName is the backup file name for local date t.
func BackupName(t time.Time) string { return "mirrord-" + t.Format("20060102") + ".db" }

// maintenanceLoop runs the daily maintenance at 03:30 in the configured
// timezone, once per local day (remembered in kv across restarts).
func (a *Agent) maintenanceLoop(ctx context.Context) {
	t := time.NewTicker(a.opts.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.maybeMaintain(ctx)
	}
}

func (a *Agent) maybeMaintain(ctx context.Context) {
	cfg := a.cfg.Load()
	loc, err := time.LoadLocation(cfg.Global.Timezone)
	if err != nil {
		loc = time.UTC
	}
	now := a.now().In(loc)
	due := time.Date(now.Year(), now.Month(), now.Day(), MaintenanceHour, MaintenanceMinute, 0, 0, loc)
	if now.Before(due) {
		return
	}
	day := now.Format("2006-01-02")
	if last, _, err := a.store.KVGet(ctx, kvMaintenanceDay); err != nil || last == day {
		return
	}
	if !a.maintRunning.CompareAndSwap(false, true) {
		return
	}
	defer a.maintRunning.Store(false)
	if err := a.Maintain(ctx, now); err != nil {
		a.log.Error("daily maintenance", "err", err)
	}
	if err := a.store.KVSet(ctx, kvMaintenanceDay, day); err != nil {
		a.log.Error("daily maintenance: remember day", "err", err)
	}
}

// Maintain runs retention, run-log cleanup, session expiry and the DB
// backup (VACUUM INTO state_dir/backups/mirrord-YYYYMMDD.db, keeping
// retention.backups files; only that file name pattern is ever rotated).
// now's location decides the backup date. Every step runs even if an
// earlier one fails; the errors are joined.
func (a *Agent) Maintain(ctx context.Context, now time.Time) error {
	cfg := a.cfg.Load()
	r := cfg.Global.Retention
	cut := func(d time.Duration) int64 { return now.Add(-d).Unix() }
	var errs []error

	res, err := a.store.Retention(ctx, store.Cutoffs{
		Runs:          cut(r.Runs.Duration),
		HealthChecks:  cut(r.HealthChecks.Duration),
		VolumeSamples: cut(r.Samples.Duration),
		Notifications: cut(RetainNotifications),
		AuditLog:      cut(RetainAuditLog),
		LoginAttempts: cut(RetainLoginAttempts),
		OndemandStats: cut(RetainOndemandStats),
	})
	if err != nil {
		errs = append(errs, err)
	}
	removedLogs, err := CleanRunLogs(filepath.Join(a.stateDir, "logs", "runs"), now.Add(-r.RunLogs.Duration))
	if err != nil {
		errs = append(errs, err)
	}
	expired, err := a.store.ExpireSessions(ctx, now.Unix(), int64(SessionIdle/time.Second))
	if err != nil {
		errs = append(errs, err)
	}
	backup, rotated, err := a.backup(ctx, now, r.Backups)
	if err != nil {
		errs = append(errs, err)
	}
	a.log.Info("daily maintenance done", "retention", res, "run_logs_removed", removedLogs,
		"sessions_expired", expired, "backup", backup, "backups_rotated", rotated)
	return errors.Join(errs...)
}

func (a *Agent) backup(ctx context.Context, now time.Time, keep int) (string, []string, error) {
	if keep <= 0 {
		keep = 14
	}
	dir := filepath.Join(a.stateDir, "backups")
	dest := filepath.Join(dir, BackupName(now))
	var err error
	if _, serr := os.Lstat(dest); serr == nil {
		dest = "" // already taken today
	} else if err = a.store.Backup(ctx, dest); err != nil {
		dest = ""
	}
	rotated, rerr := RotateBackups(dir, keep)
	return dest, rotated, errors.Join(err, rerr)
}

// RotateBackups deletes the oldest files named mirrord-YYYYMMDD.db in dir
// so that at most keep remain. Other files are never touched.
func RotateBackups(dir string, keep int) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("rotate backups: %w", err)
	}
	var names []string
	for _, e := range ents {
		if e.Type().IsRegular() && backupNameRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names) // YYYYMMDD sorts chronologically
	var removed []string
	var errs []error
	for len(names) > keep {
		p := filepath.Join(dir, names[0])
		if err := os.Remove(p); err != nil {
			errs = append(errs, fmt.Errorf("rotate backups: %w", err))
		} else {
			removed = append(removed, names[0])
		}
		names = names[1:]
	}
	return removed, errors.Join(errs...)
}

// CleanRunLogs removes run-<id>.log files from root/YYYY/MM/DD directories
// whose whole day (UTC) is older than cutoff, then the emptied directories.
// Anything not matching that layout is left alone.
func CleanRunLogs(root string, cutoff time.Time) (int, error) {
	years, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("clean run logs: %w", err)
	}
	removed := 0
	var errs []error
	for _, y := range years {
		if !y.IsDir() || !digits(y.Name(), 4) {
			continue
		}
		yDir := filepath.Join(root, y.Name())
		months, _ := os.ReadDir(yDir)
		for _, mo := range months {
			if !mo.IsDir() || !digits(mo.Name(), 2) {
				continue
			}
			mDir := filepath.Join(yDir, mo.Name())
			days, _ := os.ReadDir(mDir)
			for _, d := range days {
				if !d.IsDir() || !digits(d.Name(), 2) {
					continue
				}
				day, err := time.Parse("2006/01/02", y.Name()+"/"+mo.Name()+"/"+d.Name())
				if err != nil || !day.AddDate(0, 0, 1).Before(cutoff) {
					continue
				}
				dDir := filepath.Join(mDir, d.Name())
				files, _ := os.ReadDir(dDir)
				for _, f := range files {
					if f.Type().IsRegular() && runLogNameRe.MatchString(f.Name()) {
						if err := os.Remove(filepath.Join(dDir, f.Name())); err != nil {
							errs = append(errs, err)
						} else {
							removed++
						}
					}
				}
				_ = os.Remove(dDir) // only succeeds when empty
			}
			_ = os.Remove(mDir)
		}
		_ = os.Remove(yDir)
	}
	if len(errs) > 0 {
		return removed, fmt.Errorf("clean run logs: %w", errors.Join(errs...))
	}
	return removed, nil
}

func digits(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
