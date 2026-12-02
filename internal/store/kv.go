package store

import (
	"context"
	"fmt"
	"strconv"
)

// KVGet returns the value of key; ok is false when the key is absent.
func (s *Store) KVGet(ctx context.Context, key string) (value string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT v FROM kv WHERE k=?`, key).Scan(&value)
	if err != nil {
		if e := errNoRows("kv "+key, err); isNotFound(e) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("store: kv get %s: %w", key, err)
	}
	return value, true, nil
}

// KVSet stores value under key.
func (s *Store) KVSet(ctx context.Context, key, value string) error {
	if _, err := s.exec(ctx, `INSERT INTO kv (k, v) VALUES (?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, value); err != nil {
		return fmt.Errorf("store: kv set %s: %w", key, err)
	}
	return nil
}

// KVDelete removes key (no error if absent).
func (s *Store) KVDelete(ctx context.Context, key string) error {
	if _, err := s.exec(ctx, `DELETE FROM kv WHERE k=?`, key); err != nil {
		return fmt.Errorf("store: kv delete %s: %w", key, err)
	}
	return nil
}

// KVAdvanceInt stores the integer v under key only if key is absent or its
// current integer value is lower than v, in one statement (atomic against
// concurrent callers). It reports whether the value was advanced; false
// means the stored value is already >= v (used for TOTP replay protection).
func (s *Store) KVAdvanceInt(ctx context.Context, key string, v int64) (bool, error) {
	res, err := s.exec(ctx, `INSERT INTO kv (k, v) VALUES (?,?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v
		WHERE CAST(kv.v AS INTEGER) < CAST(excluded.v AS INTEGER)`, key, strconv.FormatInt(v, 10))
	if err != nil {
		return false, fmt.Errorf("store: kv advance %s: %w", key, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: kv advance %s: %w", key, err)
	}
	return n > 0, nil
}
