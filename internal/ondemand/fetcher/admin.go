package fetcher

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Admin endpoint defaults.
const (
	DefaultAdminAddr      = "unix:/run/mirrord-fetcher/admin.sock"
	AdminSecretFileName   = "fetcher-admin.secret"
	PurgePath             = "/admin/purge"
	ReloadPath            = "/admin/reload"
	minSecretLen          = 16
	maxPurgeRequestLength = 4096
)

// ErrUnknownMirror is returned by Purge for an id that is not configured.
var ErrUnknownMirror = errors.New("unknown instant mirror")

// PurgeRequest is the body of POST /admin/purge.
type PurgeRequest struct {
	Mirror string `json:"mirror"`
	Path   string `json:"path"` // "" = whole mirror
}

// PurgeResult answers a purge (same JSON shape as agentapi.PurgeResponse).
type PurgeResult struct {
	Mirror       string `json:"ondemand_id"`
	Path         string `json:"path"`
	RemovedFiles int64  `json:"removed_files"`
	RemovedBytes int64  `json:"removed_bytes"`
	// SkippedFiles were being downloaded during a purge-all and were left
	// alone (they are replaced by the new copy anyway).
	SkippedFiles int64 `json:"skipped_files,omitempty"`
}

// ReloadResult answers POST /admin/reload.
type ReloadResult struct {
	InstantMirrors int `json:"instant_mirrors"`
}

// ReadSecretFile reads a shared secret that must be a regular file not
// accessible by group or others (mode 0600 or stricter) and at least 16
// bytes long after trimming whitespace.
func ReadSecretFile(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("admin secret: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("admin secret %s: not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("admin secret %s: mode %#o, want 0600", path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("admin secret: %w", err)
	}
	b = bytes.TrimSpace(b)
	if len(b) < minSecretLen {
		return nil, fmt.Errorf("admin secret %s: shorter than %d bytes", path, minSecretLen)
	}
	return b, nil
}

// AdminConfig configures the admin endpoint.
type AdminConfig struct {
	// SecretFile holds the shared secret (ReadSecretFile rules). It is
	// re-read whenever its size, mtime or inode changes, so rotating the
	// secret needs no fetcher restart. Secret is used when SecretFile is "".
	SecretFile string
	Secret     []byte
	// Reload re-reads the configuration and applies it (POST /admin/reload,
	// called by the agent after a config change); nil = endpoint absent.
	Reload func() (instantMirrors int, err error)
}

// secretSource yields the current admin secret.
type secretSource struct {
	path string
	mu   sync.Mutex
	key  [3]int64 // size, mtime ns, inode of the last read
	val  []byte
	err  error
}

func (s *secretSource) get() ([]byte, error) {
	fi, err := os.Lstat(s.path)
	if err != nil {
		return nil, fmt.Errorf("admin secret: %w", err)
	}
	var ino int64
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		ino = int64(st.Ino)
	}
	key := [3]int64{fi.Size(), fi.ModTime().UnixNano(), ino}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.val == nil && s.err == nil || key != s.key {
		s.val, s.err = ReadSecretFile(s.path)
		s.key = key
	}
	return s.val, s.err
}

// AdminHandler serves the admin endpoint with a fixed secret (tests).
func (f *Fetcher) AdminHandler(secret []byte) http.Handler {
	return f.NewAdminHandler(AdminConfig{Secret: secret})
}

// NewAdminHandler serves POST /admin/purge and POST /admin/reload, guarded by
// "Authorization: Bearer <secret>".
func (f *Fetcher) NewAdminHandler(cfg AdminConfig) http.Handler {
	var src *secretSource
	if cfg.SecretFile != "" {
		src = &secretSource{path: cfg.SecretFile}
	}
	authorized := func(r *http.Request) (bool, error) {
		secret := cfg.Secret
		if src != nil {
			var err error
			if secret, err = src.get(); err != nil {
				return false, err
			}
		}
		if len(secret) == 0 {
			return false, errors.New("admin secret not configured")
		}
		want := append([]byte("Bearer "), secret...)
		return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) == 1, nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != PurgePath && (r.URL.Path != ReloadPath || cfg.Reload == nil) {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		ok, err := authorized(r)
		if err != nil {
			f.log.Error("admin secret unreadable; refusing admin requests", "err", err)
			writeJSONError(w, http.StatusServiceUnavailable, "admin secret unavailable")
			return
		}
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if r.URL.Path == ReloadPath {
			n, err := cfg.Reload()
			if err != nil {
				f.log.Error("reload failed; keeping the previous config", "err", err)
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			f.log.Info("reloaded on admin request", "instant_mirrors", n)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ReloadResult{InstantMirrors: n})
			return
		}
		var req PurgeRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxPurgeRequestLength))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad request body")
			return
		}
		ctx := r.Context()
		if req.Path == "" {
			// Purge-all never blocks on a download and must not stop half
			// way because the client gave up waiting.
			ctx = context.WithoutCancel(ctx)
		}
		res, err := f.Purge(ctx, req.Mirror, req.Path)
		switch {
		case errors.Is(err, ErrUnknownMirror):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrInvalidPath):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case err != nil:
			f.log.Error("purge failed", "mirror", req.Mirror, "path", req.Path, "err", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		default:
			f.log.Info("purged", "mirror", res.Mirror, "path", res.Path, "files", res.RemovedFiles, "bytes", res.RemovedBytes, "skipped", res.SkippedFiles)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(res)
		}
	})
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Purge removes rel (or, with rel == "", every cached regular file) from an
// instant mirror's root. A path purge waits for the same single-flight lock
// as a fetch of that path; purge-all only takes it per file when it is free
// and skips files being downloaded (reported in SkippedFiles), so it never
// waits on a long download. Symlinks are never
// followed, temp files and non-regular files are left alone, and the usage
// counter and negative cache are updated.
func (f *Fetcher) Purge(ctx context.Context, id, rel string) (PurgeResult, error) {
	m := f.mirror(id)
	if m == nil {
		return PurgeResult{}, fmt.Errorf("%w: %q", ErrUnknownMirror, id)
	}
	res := PurgeResult{Mirror: id, Path: rel}
	if rel != "" {
		target, err := SafeTarget(m.cfg.Root, rel)
		if err != nil {
			return res, err
		}
		n, err := f.purgeFile(ctx, m, target)
		if err != nil {
			return res, err
		}
		f.neg.del(negKey(id, rel))
		if n >= 0 {
			res.RemovedFiles, res.RemovedBytes = 1, n
		}
		return res, nil
	}

	rootReal, err := filepath.EvalSymlinks(m.cfg.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("resolve root: %w", err)
	}
	var files, dirs []string
	err = filepath.WalkDir(rootReal, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == rootReal {
				return err
			}
			return nil
		}
		switch {
		case d.IsDir():
			if p != rootReal {
				dirs = append(dirs, p)
			}
		case d.Type().IsRegular() && !strings.HasPrefix(d.Name(), TempPrefix):
			files = append(files, p)
		}
		return nil // WalkDir never follows symlinks
	})
	if err != nil {
		return res, fmt.Errorf("walk root: %w", err)
	}
	for _, p := range files {
		release, ok := f.flights.tryAcquire(p)
		if !ok {
			res.SkippedFiles++
			continue
		}
		n, err := f.removeLocked(m, p)
		release()
		if err != nil {
			f.log.Warn("purge file", "mirror", id, "file", p, "err", err)
			continue
		}
		if n >= 0 {
			res.RemovedFiles++
			res.RemovedBytes += n
		}
	}
	// Remove empty directories bottom-up, never the root itself.
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, d := range dirs {
		_ = os.Remove(d) // fails harmlessly when not empty
	}
	f.neg.delPrefix(negKey(id, ""))
	return res, nil
}

// purgeFile removes target under its single-flight lock if it is a regular
// file. It returns the removed size, or -1 if nothing was removed.
func (f *Fetcher) purgeFile(ctx context.Context, m *mirror, target string) (int64, error) {
	release, err := f.flights.acquire(ctx, target)
	if err != nil {
		return -1, err
	}
	defer release()
	return f.removeLocked(m, target)
}

// removeLocked removes target (lock held) if it is a regular file.
func (f *Fetcher) removeLocked(m *mirror, target string) (int64, error) {
	fi, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return -1, nil
	}
	if err != nil {
		return -1, fmt.Errorf("stat: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return -1, nil
	}
	if err := os.Remove(target); err != nil {
		return -1, fmt.Errorf("remove: %w", err)
	}
	m.usage.sub(fi.Size())
	return fi.Size(), nil
}

// AdminClient calls a fetcher's admin endpoint (used by the agent).
type AdminClient struct {
	Addr   string // host:port of the admin listener
	Secret []byte
	HTTP   *http.Client // nil = a client with a 5 minute timeout
}

// Purge asks the fetcher to purge path ("" = everything) of mirror.
func (c *AdminClient) Purge(ctx context.Context, mirror, path string) (PurgeResult, error) {
	body, err := json.Marshal(PurgeRequest{Mirror: mirror, Path: path})
	if err != nil {
		return PurgeResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+c.Addr+PurgePath, bytes.NewReader(body))
	if err != nil {
		return PurgeResult{}, fmt.Errorf("purge request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(c.Secret))
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: nil}}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return PurgeResult{}, fmt.Errorf("purge: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return PurgeResult{}, fmt.Errorf("purge: fetcher answered %d: %s", resp.StatusCode, e.Error)
	}
	var out PurgeResult
	if err := json.Unmarshal(b, &out); err != nil {
		return PurgeResult{}, fmt.Errorf("purge: decode answer: %w", err)
	}
	return out, nil
}
