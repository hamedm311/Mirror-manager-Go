package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// BootIDPath is the kernel's per-boot random id.
const BootIDPath = "/proc/sys/kernel/random/boot_id"

// ReadBootID returns the current boot id.
func ReadBootID() (string, error) {
	b, err := os.ReadFile(BootIDPath)
	if err != nil {
		return "", fmt.Errorf("read boot id: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("read boot id: empty")
	}
	return id, nil
}

// ProcessAlive reports whether pid exists and, when argv0 is non-empty and
// /proc/<pid>/cmdline is readable, whether one of its arguments has the same
// base name as argv0. The cmdline check guards against pid reuse: a sync
// started by a previous agent is only treated as alive while the process
// with that pid still looks like the sync (rsync, or the script, possibly
// behind its interpreter).
func ProcessAlive(pid int, argv0 string) bool {
	if pid <= 0 {
		return false
	}
	if err := unix.Kill(pid, 0); err != nil && !errors.Is(err, unix.EPERM) {
		return false
	}
	if argv0 == "" {
		return true
	}
	cmd, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(cmd) == 0 {
		// Zombie or unreadable: exists, but cannot be identified.
		return err == nil
	}
	want := filepath.Base(argv0)
	for _, arg := range bytes.Split(bytes.TrimRight(cmd, "\x00"), []byte{0}) {
		if filepath.Base(string(arg)) == want {
			return true
		}
	}
	return false
}
