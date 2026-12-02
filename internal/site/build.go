package site

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/lock"
)

// LockName is the build lock inside run_dir (the agent and "mirrord site
// build" never write the webroot at the same time).
const LockName = "site.lock"

// Signer signs file with the minisign secret key at keyPath, writing
// sigPath. The default shells out to minisign when it is installed.
type Signer func(ctx context.Context, keyPath, file, sigPath string) error

// Options tune Build. Zero values are production defaults.
type Options struct {
	Webroot string // default: global webroot
	LockDir string // default: global run_dir; "-" = no lock
	Signer  Signer // default: MinisignSigner (skipped with a warning if minisign is missing)
	Logger  *slog.Logger
}

// Result summarises a build.
type Result struct {
	Written   []string // webroot-relative paths rewritten
	Unchanged int
	Symlinks  []string // web names created
	Warnings  []string
}

func xmlEscape(w io.Writer, s string) error { return xml.EscapeText(w, []byte(s)) }

// Build renders the public site into the webroot atomically (temp + rename
// per file; files whose content did not change are not rewritten). It never
// writes into a mirror directory: every directory it writes is checked to be
// a real directory (not a symlink) below the webroot, and a missing
// <web_name> symlink to a mirror path is created only when nothing exists
// under that name (an existing entry is never replaced).
func Build(ctx context.Context, in Input, opt Options) (Result, error) {
	var res Result
	if in.Config == nil || in.Data == nil {
		return res, errors.New("site: config and data are required")
	}
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.Webroot == "" {
		opt.Webroot = in.Config.Global.Webroot
	}
	if opt.LockDir == "" {
		opt.LockDir = in.Config.Global.RunDir
	}
	if opt.LockDir != "-" {
		l, err := acquire(ctx, filepath.Join(opt.LockDir, LockName))
		if err != nil {
			return res, err
		}
		defer l.Release()
	}
	r, err := newRenderer(in)
	if err != nil {
		return res, err
	}
	root, err := filepath.EvalSymlinks(opt.Webroot)
	if err != nil {
		return res, fmt.Errorf("site: webroot: %w", err)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return res, fmt.Errorf("site: webroot %s is not a directory", root)
	}

	// Symlinks <web_name> → mirror path (only when missing).
	for _, it := range r.items {
		if !it.managed {
			continue
		}
		link := filepath.Join(root, it.web)
		fi, err := os.Lstat(link)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Symlink(it.mirror.Path, link); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("symlink %s: %v", it.web, err))
				continue
			}
			res.Symlinks = append(res.Symlinks, it.web)
		case err != nil:
			res.Warnings = append(res.Warnings, fmt.Sprintf("symlink %s: %v", it.web, err))
		case fi.Mode()&fs.ModeSymlink != 0:
			if t, _ := os.Readlink(link); filepath.Clean(t) != it.mirror.Path {
				res.Warnings = append(res.Warnings, fmt.Sprintf("%s points to %s, not to the configured %s (left unchanged)", it.web, t, it.mirror.Path))
			}
		}
	}

	files, err := r.files()
	if err != nil {
		return res, err
	}

	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	setupChanged := false
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		changed, err := WriteFile(root, name, files[name], 0o644)
		if err != nil {
			return res, err
		}
		if changed {
			res.Written = append(res.Written, name)
			setupChanged = setupChanged || name == "setup.sh"
		} else {
			res.Unchanged++
		}
	}

	if key := in.Config.Global.Site.SignKey; key != "" {
		sig := filepath.Join(root, "setup.sh.minisig")
		if _, err := os.Lstat(sig); setupChanged || errors.Is(err, fs.ErrNotExist) {
			if w := sign(ctx, opt, key, root); w != "" {
				res.Warnings = append(res.Warnings, w)
			} else {
				res.Written = append(res.Written, "setup.sh.minisig")
			}
		}
	}
	for _, w := range res.Warnings {
		opt.Logger.Warn("site build", "warning", w)
	}
	return res, nil
}

// Check renders the whole site in memory without touching the filesystem,
// so that "mirrord check-config" catches problems that only appear when
// site.yaml is combined with mirrors.yaml (reserved web names, unknown
// distros, bad setup snippets).
func Check(in Input) error {
	if in.Config == nil || in.Data == nil {
		return errors.New("site: config and data are required")
	}
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	r, err := newRenderer(in)
	if err != nil {
		return err
	}
	_, err = r.files()
	return err
}

// files renders every generated file of the site in memory, keyed by its
// webroot-relative path.
func (r *renderer) files() (map[string][]byte, error) {
	files, err := r.pages()
	if err != nil {
		return nil, err
	}
	if files["mirrors.json"], err = r.mirrorsJSON(); err != nil {
		return nil, fmt.Errorf("site: mirrors.json: %w", err)
	}
	if files["status.json"], err = r.statusJSON(); err != nil {
		return nil, fmt.Errorf("site: status.json: %w", err)
	}
	files["robots.txt"] = r.robots()
	files["sitemap.xml"] = r.sitemap()
	static, err := staticFiles()
	if err != nil {
		return nil, fmt.Errorf("site: assets: %w", err)
	}
	for k, v := range static {
		files[k] = v
	}
	var repos []SetupRepo
	for _, it := range r.items {
		if it.entry.Setup.Mode == "auto" {
			repos = append(repos, SetupRepo{Distro: it.entry.Setup.Distro, Path: "/" + it.web + "/", Arches: it.entry.Setup.Arches})
		}
	}
	script, err := RenderSetup(r.u.site, r.in.Data.Site.SetupVersion, repos)
	if err != nil {
		return nil, fmt.Errorf("site: %w", err)
	}
	sum := sha256.Sum256(script)
	files["setup.sh"] = script
	files["setup.sh.sha256"] = []byte(hex.EncodeToString(sum[:]) + "  setup.sh\n")
	return files, nil
}

// sign produces setup.sh.minisig through a temp file; it returns a warning
// ("" = signed).
func sign(ctx context.Context, opt Options, key, root string) string {
	signer := opt.Signer
	if signer == nil {
		if _, err := exec.LookPath("minisign"); err != nil {
			return "site.sign_key is set but minisign is not installed; setup.sh.minisig not produced"
		}
		signer = MinisignSigner
	}
	tmp := filepath.Join(root, ".mirrord-setup.sh.minisig.tmp")
	_ = os.Remove(tmp)
	if err := signer(ctx, key, filepath.Join(root, "setup.sh"), tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Sprintf("signing setup.sh failed: %v", err)
	}
	b, err := os.ReadFile(tmp)
	_ = os.Remove(tmp)
	if err != nil {
		return fmt.Sprintf("signing setup.sh: %v", err)
	}
	if _, err := WriteFile(root, "setup.sh.minisig", b, 0o644); err != nil {
		return fmt.Sprintf("signing setup.sh: %v", err)
	}
	return ""
}

// MinisignSigner runs `minisign -S -s key -m file -x sig` with no stdin (an
// encrypted key, which would prompt, fails instead of hanging) and a 1 min
// timeout.
func MinisignSigner(ctx context.Context, keyPath, file, sigPath string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "minisign", "-S", "-s", keyPath, "-m", file, "-x", sigPath)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("minisign: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func acquire(ctx context.Context, path string) (*lock.FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("site: lock dir: %w", err)
	}
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		l, err := lock.TryLock(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, lock.ErrLocked) || time.Now().After(deadline) {
			return nil, fmt.Errorf("site: build lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// WriteFile atomically writes data to root/rel (temp file in the same
// directory, fsync, rename) unless the file already has exactly that
// content. Every directory between root and the file must be a real
// directory (missing ones are created 0755); a symlink anywhere below root,
// or a non-regular target, is refused. It reports whether the file changed.
func WriteFile(root, rel string, data []byte, mode fs.FileMode) (bool, error) {
	rel = filepath.Clean(rel)
	if filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return false, fmt.Errorf("site: bad output path %q", rel)
	}
	dir := root
	parts := strings.Split(filepath.Dir(rel), string(filepath.Separator))
	if filepath.Dir(rel) == "." {
		parts = nil
	}
	for _, p := range parts {
		dir = filepath.Join(dir, p)
		fi, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(dir, 0o755); err != nil {
				return false, fmt.Errorf("site: %w", err)
			}
			continue
		}
		if err != nil {
			return false, fmt.Errorf("site: %w", err)
		}
		if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("site: refusing to write below %s: not a real directory", dir)
		}
	}
	target := filepath.Join(root, rel)
	if fi, err := os.Lstat(target); err == nil {
		if !fi.Mode().IsRegular() {
			return false, fmt.Errorf("site: refusing to replace %s: not a regular file", target)
		}
		if fi.Size() == int64(len(data)) && fi.Mode().Perm() == mode {
			if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
				return false, nil
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("site: %w", err)
	}
	f, err := os.CreateTemp(dir, ".mirrord-*.tmp")
	if err != nil {
		return false, fmt.Errorf("site: %w", err)
	}
	tmp := f.Name()
	fail := func(err error) (bool, error) {
		f.Close()
		os.Remove(tmp)
		return false, fmt.Errorf("site: write %s: %w", rel, err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, fmt.Errorf("site: write %s: %w", rel, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return false, fmt.Errorf("site: write %s: %w", rel, err)
	}
	return true, nil
}
