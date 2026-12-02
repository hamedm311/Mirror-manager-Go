package store

import (
	"context"
	"fmt"
	"strings"
)

// AuditEntry is one audited action.
type AuditEntry struct {
	ID     int64
	TS     int64
	Actor  string
	Action string
	Target string
	Detail string
	IP     string
}

// AppendAudit appends an entry and returns its id.
func (s *Store) AppendAudit(ctx context.Context, e AuditEntry) (int64, error) {
	if e.Actor == "" || e.Action == "" {
		return 0, fmt.Errorf("store: append audit: actor and action are required")
	}
	res, err := s.exec(ctx, `INSERT INTO audit_log (ts, actor, action, target, detail, ip) VALUES (?,?,?,?,?,?)`,
		e.TS, e.Actor, e.Action, e.Target, e.Detail, e.IP)
	if err != nil {
		return 0, fmt.Errorf("store: append audit: %w", err)
	}
	return res.LastInsertId()
}

// AuditFilter selects entries for ListAudit. Zero fields do not filter.
type AuditFilter struct {
	Actor  string
	Action string
	Target string
	Since  int64
	Until  int64 // exclusive
	Limit  int   // page size, default 50, max 500
	Offset int
}

// ListAudit returns one page of entries newest first and the total number of
// entries matching the filter.
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) (entries []AuditEntry, total int, err error) {
	var (
		where []string
		args  []any
	)
	for _, c := range []struct {
		col string
		v   string
	}{{"actor", f.Actor}, {"action", f.Action}, {"target", f.Target}} {
		if c.v != "" {
			where, args = append(where, c.col+"=?"), append(args, c.v)
		}
	}
	if f.Since > 0 {
		where, args = append(where, "ts>=?"), append(args, f.Since)
	}
	if f.Until > 0 {
		where, args = append(where, "ts<?"), append(args, f.Until)
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_log`+cond, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count audit: %w", err)
	}
	offset := max(f.Offset, 0)
	rows, err := s.db.QueryContext(ctx, `SELECT id, ts, actor, action, target, detail, ip FROM audit_log`+cond+
		` ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?`, append(args, clampLimit(f.Limit, 50, 500), offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Actor, &e.Action, &e.Target, &e.Detail, &e.IP); err != nil {
			return nil, 0, fmt.Errorf("store: list audit: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, total, rows.Err()
}
