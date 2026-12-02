package store

import (
	"context"
	"fmt"
	"strings"
)

// Notification is one sent (or attempted) notification.
type Notification struct {
	ID        int64
	TS        int64
	Event     string // run_failed|mirror_stale|mirror_recovered|volume_low|volume_unmounted|volume_recovered|fetcher_down|fetcher_recovered
	Subject   string // mirror/volume id
	Severity  string // info|warn|crit
	Message   string
	DedupKey  string
	Delivered string // JSON object channel -> result, default "{}"
	Read      bool
}

const notificationCols = `id, ts, event, subject, severity, message, dedup_key, delivered, read`

func scanNotification(sc rowScanner) (Notification, error) {
	var (
		n    Notification
		read int
	)
	if err := sc.Scan(&n.ID, &n.TS, &n.Event, &n.Subject, &n.Severity, &n.Message, &n.DedupKey, &n.Delivered, &read); err != nil {
		return Notification{}, err
	}
	n.Read = read != 0
	return n, nil
}

// InsertNotification stores a notification and returns its id.
func (s *Store) InsertNotification(ctx context.Context, n Notification) (int64, error) {
	if n.Delivered == "" {
		n.Delivered = "{}"
	}
	res, err := s.exec(ctx, `INSERT INTO notifications (ts, event, subject, severity, message, dedup_key, delivered, read)
		VALUES (?,?,?,?,?,?,?,?)`, n.TS, n.Event, n.Subject, n.Severity, n.Message, n.DedupKey, n.Delivered, boolInt(n.Read))
	if err != nil {
		return 0, fmt.Errorf("store: insert notification %s: %w", n.DedupKey, err)
	}
	return res.LastInsertId()
}

// SetDelivered replaces the delivery result JSON of a notification.
func (s *Store) SetDelivered(ctx context.Context, id int64, deliveredJSON string) error {
	return s.execOne(ctx, fmt.Sprintf("set delivered %d", id),
		`UPDATE notifications SET delivered=? WHERE id=?`, deliveredJSON, id)
}

// LastNotificationByDedup returns the newest notification with the dedup key.
func (s *Store) LastNotificationByDedup(ctx context.Context, key string) (Notification, error) {
	n, err := scanNotification(s.db.QueryRowContext(ctx, `SELECT `+notificationCols+` FROM notifications
		WHERE dedup_key=? ORDER BY ts DESC, id DESC LIMIT 1`, key))
	if err != nil {
		return Notification{}, errNoRows("last notification "+key, err)
	}
	return n, nil
}

// NotificationFilter selects notifications for ListNotifications.
type NotificationFilter struct {
	UnreadOnly bool
	Subject    string
	BeforeID   int64
	Limit      int // default 50, max 500
}

// ListNotifications returns notifications newest first.
func (s *Store) ListNotifications(ctx context.Context, f NotificationFilter) ([]Notification, error) {
	var (
		where []string
		args  []any
	)
	if f.UnreadOnly {
		where = append(where, "read=0")
	}
	if f.Subject != "" {
		where, args = append(where, "subject=?"), append(args, f.Subject)
	}
	if f.BeforeID > 0 {
		where, args = append(where, "id<?"), append(args, f.BeforeID)
	}
	q := `SELECT ` + notificationCols + ` FROM notifications`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, clampLimit(f.Limit, 50, 500))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list notifications: %w", err)
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list notifications: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CountUnread returns the number of unread notifications.
func (s *Store) CountUnread(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM notifications WHERE read=0`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count unread: %w", err)
	}
	return n, nil
}

// MarkRead marks the given notifications read; with no ids it marks all read.
// It returns the number of rows changed.
func (s *Store) MarkRead(ctx context.Context, ids ...int64) (int64, error) {
	q, args := `UPDATE notifications SET read=1 WHERE read=0`, []any{}
	if len(ids) > 0 {
		q += " AND id IN (?" + strings.Repeat(",?", len(ids)-1) + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("store: mark read: %w", err)
	}
	return res.RowsAffected()
}
