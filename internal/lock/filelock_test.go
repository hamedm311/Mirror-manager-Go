package lock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTryLockExclusiveInProcess(t *testing.T) {
	p := filepath.Join(t.TempDir(), "locks", "nested", "debian.lock")
	a, err := TryLock(p)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	st, err := os.Stat(filepath.Dir(p))
	if err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("parent dir mode = %v, %v", st.Mode().Perm(), err)
	}
	// second open file description on the same path must fail
	if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock err = %v, want ErrLocked", err)
	}
	if err := a.Release(); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(); err != nil { // idempotent
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("lock file must stay after release: %v", err)
	}
	b, err := TryLock(p)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	b.Release()
}

func TestTryLockValidation(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	os.WriteFile(target, nil, 0o600)
	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		path string
	}{
		{"empty", ""},
		{"relative", "x.lock"},
		{"symlink", link},
		{"directory", dir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := TryLock(tt.path)
			if err == nil {
				l.Release()
				t.Fatal("want error")
			}
			if errors.Is(err, ErrLocked) {
				t.Fatalf("validation error reported as ErrLocked: %v", err)
			}
		})
	}
}

func TestTryLockKeepsForeignContent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cron.lock")
	os.WriteFile(p, []byte("12345\n"), 0o644)
	l, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	if b, _ := os.ReadFile(p); string(b) != "12345\n" {
		t.Fatalf("content changed: %q", b)
	}
}

func TestAcquireAll(t *testing.T) {
	dir := t.TempDir()
	mirror := filepath.Join(dir, "run", "locks", "ubuntu.lock")
	legacy := filepath.Join(dir, "var", "lock", "ubuntu-sync.lock")

	t.Run("no legacy", func(t *testing.T) {
		h, err := AcquireAll(mirror, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := h.Paths(); len(got) != 1 || got[0] != mirror {
			t.Fatalf("paths = %v", got)
		}
		h.Release()
	})

	t.Run("both", func(t *testing.T) {
		h, err := AcquireAll(mirror, legacy)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{mirror, legacy} {
			if _, err := TryLock(p); !errors.Is(err, ErrLocked) {
				t.Fatalf("%s not held: %v", p, err)
			}
		}
		if err := h.Release(); err != nil {
			t.Fatal(err)
		}
		if err := h.Release(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("legacy busy releases mirror", func(t *testing.T) {
		cron, err := TryLock(legacy) // the old cron job holds its lock
		if err != nil {
			t.Fatal(err)
		}
		defer cron.Release()
		h, err := AcquireAll(mirror, legacy)
		if !errors.Is(err, ErrLocked) || h != nil {
			t.Fatalf("err = %v, h = %v", err, h)
		}
		if !strings.Contains(err.Error(), "legacy lock") {
			t.Fatalf("error does not name legacy lock: %v", err)
		}
		m, err := TryLock(mirror) // must not have leaked
		if err != nil {
			t.Fatalf("mirror lock leaked: %v", err)
		}
		m.Release()
	})

	t.Run("mirror busy leaves legacy alone", func(t *testing.T) {
		other, _ := TryLock(mirror)
		defer other.Release()
		if _, err := AcquireAll(mirror, legacy); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "mirror lock") {
			t.Fatalf("err = %v", err)
		}
		lg, err := TryLock(legacy)
		if err != nil {
			t.Fatalf("legacy lock touched: %v", err)
		}
		lg.Release()
	})

	t.Run("same path", func(t *testing.T) {
		if _, err := AcquireAll(mirror, mirror+"/."); err == nil {
			t.Fatal("same path accepted")
		}
		m, err := TryLock(mirror)
		if err != nil {
			t.Fatalf("leaked: %v", err)
		}
		m.Release()
	})
}

// TestFlockInteropWithFlockCommand checks that the external flock(1) tool, as
// used by the old cron jobs, sees mirrord's lock (skipped if not installed).
func TestFlockInteropWithFlockCommand(t *testing.T) {
	bin, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("flock(1) not installed")
	}
	p := filepath.Join(t.TempDir(), "legacy.lock")
	l, err := TryLock(p)
	if err != nil {
		t.Fatal(err)
	}
	// -n: fail immediately with exit 1 if locked; -E sets the conflict exit code.
	cmd := exec.Command(bin, "-n", "-E", "42", p, "true")
	err = cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 42 {
		t.Fatalf("flock(1) while held: %v, want exit 42", err)
	}
	l.Release()
	if err := exec.Command(bin, "-n", p, "true").Run(); err != nil {
		t.Fatalf("flock(1) after release: %v", err)
	}
}
