package runner

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// TraceLayout is the format of `date -u` in the C locale, which is what the
// old cron line (`... && date -u > /mnt2/debian/project/trace/mirror.hostbaran.com`)
// and Canonical's archive script write: e.g. "Wed Dec  2 10:04:05 UTC 2026".
const TraceLayout = "Mon Jan _2 15:04:05 UTC 2006"

// TraceContent returns the trace file content for now: one `date -u` line.
// The old system wrote nothing else (no hostname line); the host name is the
// trace file's name (Trace.File), as in the Debian/Ubuntu convention.
func TraceContent(now time.Time) []byte {
	return []byte(now.UTC().Format(TraceLayout) + "\n")
}

// WriteTrace atomically (temp file in the same directory, fsync, rename)
// writes the trace file trace.File below mirrorPath with TraceContent(now).
// Missing directories are created with mode 0755 and the file gets 0644 (it
// is published). All file operations go through an os.Root on mirrorPath,
// so a symlink planted by an upstream can never redirect the write outside
// the mirror tree.
func WriteTrace(mirrorPath string, trace *config.Trace, now time.Time) error {
	if trace == nil || trace.File == "" {
		return nil
	}
	if !filepath.IsAbs(mirrorPath) {
		return fmt.Errorf("trace: mirror path %q is not absolute", mirrorPath)
	}
	rel := trace.File
	if path.IsAbs(rel) || path.Clean(rel) != rel || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Errorf("trace: file %q must be a clean relative path", rel)
	}
	root, err := os.OpenRoot(mirrorPath)
	if err != nil {
		return fmt.Errorf("trace: open mirror root: %w", err)
	}
	defer root.Close()

	dir := path.Dir(rel)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("trace: mkdir %s: %w", dir, err)
		}
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("trace: random: %w", err)
	}
	tmp := path.Join(dir, ".mirrord-trace-"+hex.EncodeToString(rnd[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("trace: create temp: %w", err)
	}
	cleanup := func() { _ = root.Remove(tmp) }
	if _, err := f.Write(TraceContent(now)); err != nil {
		f.Close()
		cleanup()
		return fmt.Errorf("trace: write: %w", err)
	}
	// Explicit mode: the umask must not make the published file unreadable.
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		cleanup()
		return fmt.Errorf("trace: chmod: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		cleanup()
		return fmt.Errorf("trace: fsync: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("trace: close: %w", err)
	}
	if fi, err := root.Lstat(rel); err == nil && fi.IsDir() {
		cleanup()
		return fmt.Errorf("trace: %s is a directory", rel)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		cleanup()
		return fmt.Errorf("trace: stat: %w", err)
	}
	if err := root.Rename(tmp, rel); err != nil {
		cleanup()
		return fmt.Errorf("trace: rename: %w", err)
	}
	return nil
}
