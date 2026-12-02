package store

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

func perm(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestDBFileModes(t *testing.T) {
	old := syscall.Umask(0o022) // a typical permissive umask
	defer syscall.Umask(old)
	tests := []struct {
		name     string
		existing os.FileMode // 0 = file does not exist yet
	}{
		{"new file", 0},
		{"existing world-readable file", 0o644},
		{"existing world-writable file", 0o666},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mirrord.db")
			if tt.existing != 0 {
				s, err := Open(path, false)
				if err != nil {
					t.Fatal(err)
				}
				s.Close()
				if err := os.Chmod(path, tt.existing); err != nil {
					t.Fatal(err)
				}
			}
			s, err := Open(path, false)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.KVSet(ctx, "secret", "x"); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{path, path + "-wal", path + "-shm"} {
				if _, err := os.Stat(p); err != nil {
					continue // companion not present
				}
				if got := perm(t, p); got != FileMode {
					t.Errorf("%s mode %v, want %v", filepath.Base(p), got, FileMode)
				}
			}
			bk := filepath.Join(t.TempDir(), "b", "mirrord-20260101.db")
			if err := s.Backup(ctx, bk); err != nil {
				t.Fatal(err)
			}
			if got := perm(t, bk); got != BackupFileMode {
				t.Errorf("backup mode %v, want %v", got, BackupFileMode)
			}
		})
	}
}

func TestDBOpenRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.db")
	if err := os.Symlink(target, filepath.Join(dir, "mirrord.db")); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(filepath.Join(dir, "mirrord.db"), false); err == nil {
		s.Close()
		t.Fatal("writable open through a symlink succeeded")
	}
}

func TestKVAdvanceInt(t *testing.T) {
	s := newStore(t)
	steps := []struct {
		v    int64
		want bool
	}{
		{100, true},  // absent -> stored
		{100, false}, // same step: replay
		{99, false},  // older step
		{101, true},  // newer step
		{5, false},
	}
	for i, st := range steps {
		got, err := s.KVAdvanceInt(ctx, "totp", st.v)
		if err != nil || got != st.want {
			t.Fatalf("step %d (v=%d): got %v, %v; want %v", i, st.v, got, err, st.want)
		}
	}
	if v, _, _ := s.KVGet(ctx, "totp"); v != "101" {
		t.Fatalf("stored %q, want 101", v)
	}
}

func TestKVAdvanceIntConcurrentOnlyOneWins(t *testing.T) {
	s := newStore(t)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.KVAdvanceInt(ctx, "totp", 7)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent callers advanced the same step, want 1", wins.Load())
	}
}

func TestTakeLoginAttemptAtomic(t *testing.T) {
	s := newStore(t)
	const max = 3
	var took atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := s.TakeLoginAttempt(ctx, "1.2.3.4", 0, 10, max)
			if err != nil {
				t.Error(err)
			}
			if ok {
				took.Add(1)
			}
		}()
	}
	wg.Wait()
	if took.Load() != max {
		t.Fatalf("%d attempts admitted, want %d", took.Load(), max)
	}
	// Other IPs and expired attempts are not counted.
	if _, ok, _ := s.TakeLoginAttempt(ctx, "5.6.7.8", 0, 10, max); !ok {
		t.Error("other ip rejected")
	}
	if _, ok, _ := s.TakeLoginAttempt(ctx, "1.2.3.4", 11, 12, max); !ok {
		t.Error("attempts outside the window counted")
	}
	// Deleting an attempt frees a slot.
	id, ok, err := s.TakeLoginAttempt(ctx, "9.9.9.9", 0, 1, 1)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, _ := s.TakeLoginAttempt(ctx, "9.9.9.9", 0, 1, 1); ok {
		t.Fatal("limit not applied")
	}
	if err := s.DeleteLoginAttempt(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.TakeLoginAttempt(ctx, "9.9.9.9", 0, 1, 1); !ok {
		t.Fatal("slot not freed by DeleteLoginAttempt")
	}
}
