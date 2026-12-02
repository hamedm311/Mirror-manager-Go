package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

var ctx = context.Background()

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "mirrord.db"), false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenPragmasAndVersion(t *testing.T) {
	s := newStore(t)
	var mode string
	if err := s.DB().QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}
	var fk int
	if err := s.DB().QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d, %v", fk, err)
	}
	var bt int
	if err := s.DB().QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil || bt != busyTimeoutMS {
		t.Fatalf("busy_timeout = %d, %v", bt, err)
	}
	v, err := s.Version(ctx)
	if err != nil || v != SchemaVersion() || v < 1 {
		t.Fatalf("version = %d, %v; want %d", v, err, SchemaVersion())
	}
}

func TestMigrationIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	for i := 0; i < 3; i++ {
		s, err := Open(path, false)
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if err := s.KVSet(ctx, "k", "v"); err != nil {
			t.Fatal(err)
		}
		v, _ := s.Version(ctx)
		if v != SchemaVersion() {
			t.Fatalf("open #%d version %d", i, v)
		}
		s.Close()
	}
}

func TestMigrationsIncremental(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inc.db")
	v1 := fstest.MapFS{"migrations/0001_a.sql": {Data: []byte("CREATE TABLE a (x INTEGER);")}}
	s, err := open(ctx, path, false, v1)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	v2 := fstest.MapFS{
		"migrations/0001_a.sql": {Data: []byte("CREATE TABLE a (x INTEGER);")},
		"migrations/0002_b.sql": {Data: []byte("CREATE TABLE b (y INTEGER); INSERT INTO b VALUES (1);")},
	}
	// read-only open of an older DB must fail and not migrate
	if _, err := open(ctx, path, true, v2); !errors.Is(err, ErrSchemaOutdated) {
		t.Fatalf("ro open of old schema: %v, want ErrSchemaOutdated", err)
	}
	s, err = open(ctx, path, false, v2)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.DB().QueryRow("SELECT count(*) FROM b").Scan(&n); err != nil || n != 1 {
		t.Fatalf("b rows = %d, %v", n, err)
	}
	s.Close()
	// reopening does not re-run 0002 (would duplicate the row / fail CREATE)
	s, err = open(ctx, path, false, v2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DB().QueryRow("SELECT count(*) FROM b").Scan(&n); err != nil || n != 1 {
		t.Fatalf("after reopen b rows = %d, %v", n, err)
	}
	s.Close()
	// binary older than DB
	if _, err := open(ctx, path, false, v1); !errors.Is(err, ErrSchemaNewer) {
		t.Fatalf("open newer DB with older binary: %v", err)
	}
	if _, err := open(ctx, path, true, v1); !errors.Is(err, ErrSchemaNewer) {
		t.Fatalf("ro open newer DB with older binary: %v", err)
	}
}

func TestMigrationFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.db")
	bad := fstest.MapFS{
		"migrations/0001_a.sql": {Data: []byte("CREATE TABLE a (x INTEGER);")},
		"migrations/0002_b.sql": {Data: []byte("CREATE TABLE b (y INTEGER); THIS IS NOT SQL;")},
	}
	if _, err := open(ctx, path, false, bad); err == nil {
		t.Fatal("want error from broken migration")
	}
	good := fstest.MapFS{"migrations/0001_a.sql": bad["migrations/0001_a.sql"]}
	s, err := open(ctx, path, false, good)
	if err != nil {
		t.Fatalf("version 1 must have been committed: %v", err)
	}
	defer s.Close()
	if v, _ := s.Version(ctx); v != 1 {
		t.Fatalf("version = %d, want 1", v)
	}
	var n int
	if err := s.DB().QueryRow("SELECT count(*) FROM sqlite_master WHERE name='b'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("table b must be rolled back: n=%d err=%v", n, err)
	}
}

func TestLoadMigrationsValidation(t *testing.T) {
	tests := []struct {
		name string
		fs   fstest.MapFS
		ok   bool
	}{
		{"gap", fstest.MapFS{"migrations/0001_a.sql": {}, "migrations/0003_c.sql": {}}, false},
		{"dup", fstest.MapFS{"migrations/0001_a.sql": {}, "migrations/001_b.sql": {}}, false},
		{"noprefix", fstest.MapFS{"migrations/init.sql": {}}, false},
		{"zero", fstest.MapFS{"migrations/0000_a.sql": {}}, false},
		{"ok", fstest.MapFS{"migrations/0002_b.sql": {}, "migrations/0001_a.sql": {}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms, err := loadMigrations(tt.fs)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
			if tt.ok && (ms[0].version != 1 || ms[1].version != 2) {
				t.Fatalf("not sorted: %+v", ms)
			}
		})
	}
	if _, err := loadMigrations(migrationFS); err != nil {
		t.Fatalf("embedded migrations invalid: %v", err)
	}
}

func TestReadOnlyOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ro.db")
	w, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.KVSet(ctx, "a", "1"); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path, true)
	if err != nil {
		t.Fatalf("ro open: %v", err)
	}
	defer r.Close()
	if !r.ReadOnly() {
		t.Fatal("ReadOnly() = false")
	}
	if v, ok, err := r.KVGet(ctx, "a"); err != nil || !ok || v != "1" {
		t.Fatalf("ro read = %q %v %v", v, ok, err)
	}
	if err := r.KVSet(ctx, "a", "2"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("ro write err = %v, want ErrReadOnly", err)
	}
	// even raw SQL must fail on the read-only handle
	if _, err := r.DB().Exec(`INSERT INTO kv VALUES ('x','y')`); err == nil {
		t.Fatal("raw write on read-only handle succeeded")
	}
	// writer still sees its own data and can keep writing while reader is open
	if err := w.KVSet(ctx, "a", "3"); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := r.KVGet(ctx, "a"); v != "3" {
		t.Fatalf("reader sees %q, want 3", v)
	}
}

func TestReadOnlyOpenMissingFile(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "nope.db"), true); err == nil {
		t.Fatal("ro open of missing file must fail")
	}
}

func TestKV(t *testing.T) {
	s := newStore(t)
	if _, ok, err := s.KVGet(ctx, "missing"); ok || err != nil {
		t.Fatalf("missing key: ok=%v err=%v", ok, err)
	}
	for _, v := range []string{"one", "two", ""} {
		if err := s.KVSet(ctx, "k", v); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.KVGet(ctx, "k")
		if err != nil || !ok || got != v {
			t.Fatalf("KVGet = %q %v %v, want %q", got, ok, err, v)
		}
	}
	if err := s.KVDelete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.KVGet(ctx, "k"); ok {
		t.Fatal("key still present after delete")
	}
}

func TestBackup(t *testing.T) {
	s := newStore(t)
	if err := s.KVSet(ctx, "x", "y"); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "backups", "mirrord-20260101.db")
	if err := s.Backup(ctx, dest); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if err := s.Backup(ctx, dest); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second backup err = %v, want ErrExist", err)
	}
	b, err := Open(dest, true)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer b.Close()
	if v, ok, _ := b.KVGet(ctx, "x"); !ok || v != "y" {
		t.Fatalf("backup content = %q %v", v, ok)
	}
}
