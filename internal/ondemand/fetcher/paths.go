package fetcher

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// TempPrefix starts the name of every in-progress download. nginx denies it
// and SafeTarget refuses it as a request path segment.
const TempPrefix = ".od-tmp-"

const (
	maxRelLen     = 1024
	maxSegmentLen = 255
)

// ErrInvalidPath is returned (wrapped) by SafeTarget for every rejected path.
var ErrInvalidPath = errors.New("invalid path")

// ValidRel checks the lexical rules of the old paths.safe_target: non-empty,
// ≤1024 bytes, valid UTF-8, no surrounding whitespace, no NUL or control
// characters, no empty, "." or ".." segments, no segment starting with
// ".od-tmp-" and no segment longer than 255 bytes.
func ValidRel(rel string) error {
	switch {
	case rel == "":
		return fmt.Errorf("%w: empty", ErrInvalidPath)
	case len(rel) > maxRelLen:
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidPath, maxRelLen)
	case !utf8.ValidString(rel):
		return fmt.Errorf("%w: not valid UTF-8", ErrInvalidPath)
	case rel != strings.TrimSpace(rel):
		return fmt.Errorf("%w: surrounding whitespace", ErrInvalidPath)
	}
	for _, seg := range strings.Split(rel, "/") {
		switch {
		case seg == "":
			return fmt.Errorf("%w: empty segment", ErrInvalidPath)
		case seg == "." || seg == "..":
			return fmt.Errorf("%w: %q segment", ErrInvalidPath, seg)
		case strings.HasPrefix(seg, TempPrefix):
			return fmt.Errorf("%w: temp file name", ErrInvalidPath)
		case len(seg) > maxSegmentLen:
			return fmt.Errorf("%w: segment longer than %d bytes", ErrInvalidPath, maxSegmentLen)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
				return fmt.Errorf("%w: control character", ErrInvalidPath)
			}
		}
	}
	return nil
}

// SafeTarget maps rel to an absolute path under root (resolved with
// EvalSymlinks; root must exist). Besides ValidRel it rejects existing
// intermediate components that are symlinks or not directories, and checks
// that the resolved parent directory stays under the resolved root — a
// canonical check, not a string prefix on the raw input.
func SafeTarget(root, rel string) (string, error) {
	if err := ValidRel(rel); err != nil {
		return "", err
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %s: %w", root, err)
	}
	segs := strings.Split(rel, "/")
	cur := rootReal
	for _, s := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, s)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			break // nothing deeper exists either
		}
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: symlink in path", ErrInvalidPath)
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("%w: intermediate component is not a directory", ErrInvalidPath)
		}
	}
	target := filepath.Join(append([]string{rootReal}, segs...)...)
	parent, err := realpath(filepath.Dir(target))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	if parent != rootReal && !strings.HasPrefix(parent, rootReal+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: escapes the root", ErrInvalidPath)
	}
	return target, nil
}

// realpath resolves p like Python's os.path.realpath: the longest existing
// prefix is resolved with EvalSymlinks and the missing rest appended.
func realpath(p string) (string, error) {
	var rest []string
	for {
		r, err := filepath.EvalSymlinks(p)
		if err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				r = filepath.Join(r, rest[i])
			}
			return r, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		rest = append(rest, filepath.Base(p))
		p = parent
	}
}

// EscapePath percent-encodes each segment of rel (UTF-8 for non-ASCII), so
// "a b/ü?.deb" becomes "a%20b/%C3%BC%3F.deb".
func EscapePath(rel string) string {
	segs := strings.Split(rel, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// StaticPrefix is nginx's internal location for stored files; the vhost
// generator (internal/ondemand) aliases StaticPrefix + <id>/ to the root.
const StaticPrefix = "/__od-static/"

// AccelPath is the X-Accel-Redirect value for rel of mirror id.
func AccelPath(id, rel string) string {
	return StaticPrefix + url.PathEscape(id) + "/" + EscapePath(rel)
}

// requestRel extracts the cache-relative path from a decoded request path:
// leading slash removed and runs of slashes collapsed (the old fetcher did
// the same, nginx sends the raw URI).
func requestRel(p string) string {
	var b strings.Builder
	prevSlash := true // drops the leading slash(es)
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '/' {
			if prevSlash {
				continue
			}
			prevSlash = true
		} else {
			prevSlash = false
		}
		b.WriteByte(c)
	}
	return b.String()
}
