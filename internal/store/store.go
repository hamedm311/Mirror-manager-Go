package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	_ "github.com/ncruces/go-sqlite3/driver" // registers "sqlite3"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// busyTimeoutMS is how long a connection waits for a competing lock.
const busyTimeoutMS = 10000

// FileMode is the mode of the database file and its -wal/-shm companions:
// it holds password hashes, TOTP secrets and session hashes, so it is never
// world-readable (owner rw, group r for the panel's read-only open).
const FileMode os.FileMode = 0o640

// Store is an open mirrord database.
type Store struct {
	db       *sql.DB
	path     string
	readOnly bool
}

type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations returns the embedded migrations sorted by version. File names
// must be NNNN_description.sql with versions 1..n and no gaps.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	names, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	var ms []migration
	for _, n := range names {
		base := filepath.Base(n)
		prefix, _, ok := strings.Cut(base, "_")
		if !ok {
			return nil, fmt.Errorf("migration %q: name must be NNNN_description.sql", base)
		}
		v, err := strconv.Atoi(prefix)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("migration %q: bad version prefix", base)
		}
		body, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", base, err)
		}
		ms = append(ms, migration{version: v, name: base, sql: string(body)})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].version < ms[j].version })
	for i, m := range ms {
		if m.version != i+1 {
			return nil, fmt.Errorf("migration %q: expected version %d (no gaps or duplicates)", m.name, i+1)
		}
	}
	return ms, nil
}

// SchemaVersion is the schema version this binary migrates to.
func SchemaVersion() int {
	ms, err := loadMigrations(migrationFS)
	if err != nil {
		panic(err) // embedded files are fixed at build time; covered by tests
	}
	return len(ms)
}

func dsn(path string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS))
	q.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		q.Set("mode", "ro")
		q.Set("vfs", roVFSName)
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "journal_mode(wal)")
		q.Add("_pragma", "synchronous(normal)")
		q.Set("_txlock", "immediate")
	}
	u := url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: q.Encode()}
	return u.String()
}

// Open opens the database at path. A writable open (agent) creates the file if
// needed, enables WAL and applies pending migrations. A read-only open (panel)
// never migrates and fails with ErrSchemaOutdated or ErrSchemaNewer when the
// file's schema does not match this binary.
func Open(path string, readOnly bool) (*Store, error) {
	return open(context.Background(), path, readOnly, migrationFS)
}

func open(ctx context.Context, path string, readOnly bool, fsys fs.FS) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("store: resolve %q: %w", path, err)
	}
	ms, err := loadMigrations(fsys)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if !readOnly {
		// Create the file with FileMode before SQLite does (it would use
		// 0666 & umask); SQLite gives -wal/-journal the main file's mode.
		if err := ensureMode(abs, true); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite3", dsn(abs, readOnly))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", abs, err)
	}
	s := &Store{db: db, path: abs, readOnly: readOnly}
	if readOnly {
		v, err := s.userVersion(ctx)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("store: open %s read-only: %w", abs, err)
		}
		switch {
		case v < len(ms):
			db.Close()
			return nil, fmt.Errorf("%w: %s has version %d, want %d", ErrSchemaOutdated, abs, v, len(ms))
		case v > len(ms):
			db.Close()
			return nil, fmt.Errorf("%w: %s has version %d, want %d", ErrSchemaNewer, abs, v, len(ms))
		}
		return s, nil
	}
	if err := s.migrate(ctx, ms); err != nil {
		db.Close()
		return nil, err
	}
	// The -shm file is created with the umask; tighten every companion.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := ensureMode(abs+suffix, false); err != nil {
			db.Close()
			return nil, err
		}
	}
	return s, nil
}

// ensureMode makes path's permission bits FileMode. A missing file is
// created empty (exclusive, no symlink follow) when create is set, else
// ignored. Ownership is left alone (the operator may chgrp the file to the
// panel's group).
func ensureMode(path string, create bool) error {
	if create {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, FileMode)
		switch {
		case err == nil:
			if cerr := f.Close(); cerr != nil {
				return fmt.Errorf("store: create %s: %w", path, cerr)
			}
		case !errors.Is(err, os.ErrExist):
			return fmt.Errorf("store: create %s: %w", path, err)
		}
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: stat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("store: %s is not a regular file", path)
	}
	if fi.Mode().Perm() != FileMode {
		if err := os.Chmod(path, FileMode); err != nil {
			return fmt.Errorf("store: chmod %s: %w", path, err)
		}
	}
	return nil
}

func (s *Store) userVersion(ctx context.Context) (int, error) {
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("read user_version: %w", err)
	}
	return v, nil
}

// migrate applies every migration above the current user_version, each in its
// own transaction together with the user_version bump.
func (s *Store) migrate(ctx context.Context, ms []migration) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	defer conn.Close()
	var cur int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&cur); err != nil {
		return fmt.Errorf("store: migrate: read user_version: %w", err)
	}
	if cur > len(ms) {
		return fmt.Errorf("%w: %s has version %d, binary knows %d", ErrSchemaNewer, s.path, cur, len(ms))
	}
	for _, m := range ms[cur:] {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("store: migration %s: begin: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
		// PRAGMA does not take bound parameters; version is an int we generated.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %s: set user_version: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: migration %s: commit: %w", m.name, err)
		}
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Path is the absolute path of the database file.
func (s *Store) Path() string { return s.path }

// ReadOnly reports whether the store was opened read-only.
func (s *Store) ReadOnly() bool { return s.readOnly }

// Version returns the schema version recorded in the file.
func (s *Store) Version(ctx context.Context) (int, error) { return s.userVersion(ctx) }

// DB exposes the underlying handle for ad-hoc read queries (tests, diagnostics).
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) writable() error {
	if s.readOnly {
		return ErrReadOnly
	}
	return nil
}

// inTx runs fn inside a write (IMMEDIATE) transaction.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := s.writable(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// exec runs a single write statement.
func (s *Store) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	return s.db.ExecContext(ctx, q, args...)
}

// execOne runs a write that must affect exactly one row, else ErrNotFound.
func (s *Store) execOne(ctx context.Context, what, q string, args ...any) error {
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	if n == 0 {
		return fmt.Errorf("store: %s: %w", what, ErrNotFound)
	}
	return nil
}

// nz maps the "unset" zero value to NULL.
func nz[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// nptr maps a nil pointer to NULL.
func nptr[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// ni64 converts a scanned NullInt64 to 0-for-NULL.
func ni64(n sql.NullInt64) int64 {
	if n.Valid {
		return n.Int64
	}
	return 0
}

// pi64 converts a scanned NullInt64 to nil-for-NULL.
func pi64(n sql.NullInt64) *int64 {
	if n.Valid {
		v := n.Int64
		return &v
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// clampLimit applies a default and an upper bound to list sizes.
func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// errNoRows maps sql.ErrNoRows to ErrNotFound.
func errNoRows(what string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: %s: %w", what, ErrNotFound)
	}
	return fmt.Errorf("store: %s: %w", what, err)
}
