package store

import (
	"context"
	"database/sql"
	"fmt"
)

// VolumeRow is the last observed state of a configured volume.
type VolumeRow struct {
	ID         string
	Mount      string
	UUID       string
	Mounted    bool
	OK         bool
	Detail     string
	TotalBytes int64 // 0 = unknown
	FreeBytes  int64
	CheckedAt  int64
}

// VolumeSample is one point of a volume's free-space history.
type VolumeSample struct {
	VolumeID   string
	TS         int64
	TotalBytes int64
	FreeBytes  int64
}

// UpsertVolume stores the latest state of a volume.
func (s *Store) UpsertVolume(ctx context.Context, v VolumeRow) error {
	_, err := s.exec(ctx, `INSERT INTO volumes (id, mount, uuid, mounted, ok, detail, total_bytes, free_bytes, checked_at)
		VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET mount=excluded.mount, uuid=excluded.uuid,
		mounted=excluded.mounted, ok=excluded.ok, detail=excluded.detail, total_bytes=excluded.total_bytes,
		free_bytes=excluded.free_bytes, checked_at=excluded.checked_at`,
		v.ID, v.Mount, v.UUID, boolInt(v.Mounted), boolInt(v.OK), v.Detail, nz(v.TotalBytes), nz(v.FreeBytes), nz(v.CheckedAt))
	if err != nil {
		return fmt.Errorf("store: upsert volume %s: %w", v.ID, err)
	}
	return nil
}

func scanVolume(sc rowScanner) (VolumeRow, error) {
	var (
		v                      VolumeRow
		mounted, ok            int
		total, free, checkedAt sql.NullInt64
	)
	if err := sc.Scan(&v.ID, &v.Mount, &v.UUID, &mounted, &ok, &v.Detail, &total, &free, &checkedAt); err != nil {
		return VolumeRow{}, err
	}
	v.Mounted, v.OK = mounted != 0, ok != 0
	v.TotalBytes, v.FreeBytes, v.CheckedAt = ni64(total), ni64(free), ni64(checkedAt)
	return v, nil
}

const volumeCols = `id, mount, uuid, mounted, ok, detail, total_bytes, free_bytes, checked_at`

// GetVolume returns one volume row.
func (s *Store) GetVolume(ctx context.Context, id string) (VolumeRow, error) {
	v, err := scanVolume(s.db.QueryRowContext(ctx, `SELECT `+volumeCols+` FROM volumes WHERE id=?`, id))
	if err != nil {
		return VolumeRow{}, errNoRows("volume "+id, err)
	}
	return v, nil
}

// ListVolumes returns all volume rows ordered by id.
func (s *Store) ListVolumes(ctx context.Context) ([]VolumeRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+volumeCols+` FROM volumes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list volumes: %w", err)
	}
	defer rows.Close()
	var out []VolumeRow
	for rows.Next() {
		v, err := scanVolume(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list volumes: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AddVolumeSample records a free-space sample (replacing one at the same ts).
func (s *Store) AddVolumeSample(ctx context.Context, v VolumeSample) error {
	_, err := s.exec(ctx, `INSERT OR REPLACE INTO volume_samples (volume_id, ts, total_bytes, free_bytes) VALUES (?,?,?,?)`,
		v.VolumeID, v.TS, v.TotalBytes, v.FreeBytes)
	if err != nil {
		return fmt.Errorf("store: add volume sample %s: %w", v.VolumeID, err)
	}
	return nil
}

// ListVolumeSamples returns samples of a volume with ts >= since, oldest first.
func (s *Store) ListVolumeSamples(ctx context.Context, volumeID string, since int64) ([]VolumeSample, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT volume_id, ts, total_bytes, free_bytes FROM volume_samples
		WHERE volume_id=? AND ts>=? ORDER BY ts`, volumeID, since)
	if err != nil {
		return nil, fmt.Errorf("store: list volume samples %s: %w", volumeID, err)
	}
	defer rows.Close()
	var out []VolumeSample
	for rows.Next() {
		var v VolumeSample
		if err := rows.Scan(&v.VolumeID, &v.TS, &v.TotalBytes, &v.FreeBytes); err != nil {
			return nil, fmt.Errorf("store: list volume samples %s: %w", volumeID, err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
