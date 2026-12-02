package fetcher

import (
	"net/http"
	"os"

	"golang.org/x/sys/unix"
)

// The origin's cache validators of a stored file are kept in extended
// attributes of the file itself, so a revalidation (ttl > 0) asks the origin
// with the origin's own Last-Modified / ETag instead of the local mtime. The
// mtime is the download (or last revalidation) time and only measures the
// age: an origin that is itself a mirror keeps upstream mtimes, so a file
// replaced there with an older Last-Modified than our download time would
// otherwise answer 304 forever.
//
// Filesystems without user xattrs simply do not store them; the fetcher then
// falls back to If-Modified-Since: <mtime> (the old system's behaviour).
const (
	xattrLastModified = "user.mirrord.last_modified"
	xattrETag         = "user.mirrord.etag"
	maxValidatorLen   = 256
)

// validators are the origin's cache validators of one stored file.
type validators struct {
	lastModified string
	etag         string
}

func (v validators) empty() bool { return v.lastModified == "" && v.etag == "" }

// cleanValidator accepts a header value only if it is short printable ASCII
// (it is stored on disk and sent back to the origin).
func cleanValidator(s string) string {
	if len(s) == 0 || len(s) > maxValidatorLen {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return ""
		}
	}
	return s
}

func validatorsFrom(h http.Header) validators {
	v := validators{etag: cleanValidator(h.Get("ETag"))}
	if lm := cleanValidator(h.Get("Last-Modified")); lm != "" {
		if _, err := http.ParseTime(lm); err == nil {
			v.lastModified = lm
		}
	}
	return v
}

// saveValidatorsFd stores v on an open file (the temp file before publish).
// Errors (no xattr support) are ignored: the mtime fallback still works.
func saveValidatorsFd(f *os.File, v validators) {
	fd := int(f.Fd())
	for _, a := range []struct{ name, val string }{{xattrLastModified, v.lastModified}, {xattrETag, v.etag}} {
		if a.val == "" {
			_ = unix.Fremovexattr(fd, a.name)
			continue
		}
		_ = unix.Fsetxattr(fd, a.name, []byte(a.val), 0)
	}
}

// updateValidators refreshes the validators of a published file after a 304
// that carried new ones (missing headers keep the stored values).
func updateValidators(path string, h http.Header) {
	v := validatorsFrom(h)
	if v.lastModified != "" {
		_ = unix.Lsetxattr(path, xattrLastModified, []byte(v.lastModified), 0)
	}
	if v.etag != "" {
		_ = unix.Lsetxattr(path, xattrETag, []byte(v.etag), 0)
	}
}

// loadValidators reads the stored validators of path ("" when absent).
func loadValidators(path string) validators {
	get := func(name string) string {
		buf := make([]byte, maxValidatorLen)
		n, err := unix.Lgetxattr(path, name, buf)
		if err != nil || n <= 0 {
			return ""
		}
		return cleanValidator(string(buf[:n]))
	}
	return validators{lastModified: get(xattrLastModified), etag: get(xattrETag)}
}
