package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ErrLocked is returned when the lock is held by another open file description
// (another process, or another FileLock in this process).
var ErrLocked = errors.New("lock: already locked")

// FileLock is a held flock on a file.
type FileLock struct {
	path string
	f    *os.File
}

// TryLock opens (creating if needed, mode 0640) path and takes a non-blocking
// exclusive flock on it. A missing parent directory is created with mode 0750.
// Symlinks at path are refused (O_NOFOLLOW). The file content is never
// changed, so foreign lock files (legacy cron) are safe to lock.
func TryLock(path string) (*FileLock, error) {
	if path == "" || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("lock: path %q must be absolute", path)
	}
	path = filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("lock: create dir for %s: %w", path, err)
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o640)
	if err != nil {
		return nil, fmt.Errorf("lock: open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock: %s: %w", path, ErrLocked)
		}
		return nil, fmt.Errorf("lock: flock %s: %w", path, err)
	}
	return &FileLock{path: path, f: f}, nil
}

// Path is the lock file path.
func (l *FileLock) Path() string { return l.path }

// Release unlocks and closes the file. It is safe to call more than once.
// The file itself is left in place.
func (l *FileLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	// Closing the last fd of the open file description drops the flock;
	// unlock explicitly first so a leaked dup cannot keep it.
	uerr := unix.Flock(int(f.Fd()), unix.LOCK_UN)
	cerr := f.Close()
	if uerr != nil {
		return fmt.Errorf("lock: unlock %s: %w", l.path, uerr)
	}
	if cerr != nil {
		return fmt.Errorf("lock: close %s: %w", l.path, cerr)
	}
	return nil
}

// Held is the set of file locks taken by AcquireAll.
type Held struct {
	locks []*FileLock
}

// Paths returns the held lock paths in acquisition order.
func (h *Held) Paths() []string {
	out := make([]string, 0, len(h.locks))
	for _, l := range h.locks {
		out = append(out, l.path)
	}
	return out
}

// Release releases all locks in reverse order; safe to call more than once.
func (h *Held) Release() error {
	var errs []error
	for i := len(h.locks) - 1; i >= 0; i-- {
		errs = append(errs, h.locks[i].Release())
	}
	h.locks = nil
	return errors.Join(errs...)
}

// AcquireAll takes the mirror lock and, when legacyPath is non-empty, the
// legacy cron lock. Either both are held on return or neither is: if the
// legacy lock is busy the mirror lock is released again. The error wraps
// ErrLocked when a lock is held elsewhere and names the busy path.
func AcquireAll(mirrorPath, legacyPath string) (*Held, error) {
	m, err := TryLock(mirrorPath)
	if err != nil {
		return nil, fmt.Errorf("mirror lock: %w", err)
	}
	h := &Held{locks: []*FileLock{m}}
	if legacyPath == "" {
		return h, nil
	}
	if filepath.Clean(legacyPath) == m.path {
		return nil, errors.Join(fmt.Errorf("lock: legacy lock %s equals mirror lock", legacyPath), h.Release())
	}
	lg, err := TryLock(legacyPath)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("legacy lock: %w", err), h.Release())
	}
	h.locks = append(h.locks, lg)
	return h, nil
}
