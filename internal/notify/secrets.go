package notify

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// maxSecretBytes bounds a secret file.
const maxSecretBytes = 4096

// ErrSecretMode is returned for a secret file readable or writable by group
// or others.
var ErrSecretMode = errors.New("secret file permissions are too open (need 0600 or stricter)")

// ReadSecret reads a secret file: it must be a regular file (symlinks are
// not followed) with no group/other permission bits. Surrounding
// whitespace (the trailing newline of `echo x > file`) is removed.
func ReadSecret(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // NONBLOCK: a FIFO must not hang us
	if err != nil {
		return "", fmt.Errorf("secret %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("secret %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("secret %s: not a regular file", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("secret %s: mode %04o: %w", path, perm, ErrSecretMode)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSecretBytes+1))
	if err != nil {
		return "", fmt.Errorf("secret %s: %w", path, err)
	}
	if len(b) > maxSecretBytes {
		return "", fmt.Errorf("secret %s: larger than %d bytes", path, maxSecretBytes)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("secret %s: empty", path)
	}
	return s, nil
}
