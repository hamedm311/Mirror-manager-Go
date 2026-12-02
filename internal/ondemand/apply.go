package ondemand

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Runner executes nginx (the binary from mirrord.yaml nginx_bin) and returns
// its combined output. Tests inject a fake.
type Runner func(ctx context.Context, bin string, args ...string) ([]byte, error)

// ExecRunner runs the command directly (no shell) with a 60 s timeout.
func ExecRunner(ctx context.Context, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return exec.CommandContext(ctx, bin, args...).CombinedOutput()
}

// ApplyOptions configure Apply.
type ApplyOptions struct {
	ConfDir  string   // default nginx.conf_dir
	NginxBin string   // default nginx_bin
	Args     []string // extra arguments before -t / -s reload (e.g. -p/-c in tests)
	Run      Runner   // default ExecRunner
	Conf     ConfOptions
}

// ApplyResult reports what Apply did.
type ApplyResult struct {
	Written  []string
	Removed  []string
	Reloaded bool
}

// Changed reports whether any file changed.
func (r ApplyResult) Changed() bool { return len(r.Written)+len(r.Removed) > 0 }

// Apply brings conf_dir in line with ondemand.yaml: changed vhost files are
// written (temp file in conf_dir that nginx's *.conf include never matches,
// then rename), vhosts of mirrors removed from ondemand.yaml are deleted, then
// `nginx -t` validates the whole configuration and `nginx -s reload`
// activates it. If the test or the reload fails, every file is rolled back
// to its previous content and the error (with nginx's output) is returned.
// Only files starting with ManagedMarker are ever modified or removed; when
// nothing changed, nginx is not run at all.
func Apply(ctx context.Context, cfg *config.Config, opt ApplyOptions) (ApplyResult, error) {
	var res ApplyResult
	if opt.ConfDir == "" {
		opt.ConfDir = cfg.Global.Nginx.ConfDir
	}
	if opt.NginxBin == "" {
		opt.NginxBin = cfg.Global.NginxBin
	}
	if opt.Run == nil {
		opt.Run = ExecRunner
	}
	if opt.Conf.FetcherAddr == "" {
		c := OptionsFrom(cfg.Global)
		c.AcmeRoot, c.ListenHTTP, c.ListenHTTPS, c.CertExists = opt.Conf.AcmeRoot, opt.Conf.ListenHTTP, opt.Conf.ListenHTTPS, opt.Conf.CertExists
		opt.Conf = c
	}
	desired, err := DesiredFiles(cfg, opt.Conf)
	if err != nil {
		return res, err
	}
	current, err := managedFiles(opt.ConfDir)
	if err != nil {
		return res, err
	}
	var write, remove []string
	for name, b := range desired {
		if old, ok := current[name]; !ok || !bytes.Equal(old, b) {
			write = append(write, name)
		}
	}
	for name := range current {
		if _, ok := desired[name]; !ok {
			remove = append(remove, name)
		}
	}
	if len(write)+len(remove) == 0 {
		return res, nil
	}
	slices.Sort(write)
	slices.Sort(remove)
	if err := os.MkdirAll(opt.ConfDir, 0o755); err != nil {
		return res, fmt.Errorf("nginx conf dir: %w", err)
	}
	for _, name := range write {
		if p := filepath.Join(opt.ConfDir, name); isForeign(p) {
			return res, fmt.Errorf("nginx: %s exists and is not managed by mirrord; refusing to overwrite it", p)
		}
	}

	// From here on every change is undone on failure.
	rollback := func() error {
		var errs []error
		for _, name := range append(slices.Clone(write), remove...) {
			p := filepath.Join(opt.ConfDir, name)
			if old, ok := current[name]; ok {
				errs = append(errs, writeAtomic(p, old))
			} else if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	fail := func(err error) (ApplyResult, error) {
		if rerr := rollback(); rerr != nil {
			return ApplyResult{}, fmt.Errorf("%w (rollback failed too: %v)", err, rerr)
		}
		return ApplyResult{}, fmt.Errorf("%w; previous nginx files restored", err)
	}
	for _, name := range write {
		if err := writeAtomic(filepath.Join(opt.ConfDir, name), desired[name]); err != nil {
			return fail(fmt.Errorf("nginx: write %s: %w", name, err))
		}
	}
	for _, name := range remove {
		if err := os.Remove(filepath.Join(opt.ConfDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(fmt.Errorf("nginx: remove %s: %w", name, err))
		}
	}
	if out, err := opt.Run(ctx, opt.NginxBin, append(slices.Clone(opt.Args), "-t", "-q")...); err != nil {
		return fail(fmt.Errorf("nginx -t rejected the generated configuration: %v: %s", err, trimOut(out)))
	}
	if out, err := opt.Run(ctx, opt.NginxBin, append(slices.Clone(opt.Args), "-s", "reload")...); err != nil {
		return fail(fmt.Errorf("nginx -s reload failed: %v: %s", err, trimOut(out)))
	}
	res.Written, res.Removed, res.Reloaded = write, remove, true
	return res, nil
}

func trimOut(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 2000 {
		s = s[:2000] + "…"
	}
	return s
}

// isManagedName reports whether name is one of the file names Apply owns.
func isManagedName(name string) bool {
	if name == LogFormatFile {
		return true
	}
	id, ok := strings.CutPrefix(name, ConfPrefix)
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, ConfSuffix)
	return ok && odIDRe.MatchString(id)
}

// managedFiles reads the regular files of dir with a managed name whose
// first line starts with ManagedMarker.
func managedFiles(dir string) (map[string][]byte, error) {
	out := map[string][]byte{}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("nginx conf dir: %w", err)
	}
	for _, e := range ents {
		if !isManagedName(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("nginx conf dir: %w", err)
		}
		if bytes.HasPrefix(b, []byte(ManagedMarker)) {
			out[e.Name()] = b
		}
	}
	return out, nil
}

// isForeign reports whether p exists but is not a file mirrord generated.
func isForeign(p string) bool {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil || !fi.Mode().IsRegular() {
		return true
	}
	f, err := os.Open(p)
	if err != nil {
		return true
	}
	defer f.Close()
	line, _ := bufio.NewReader(f).ReadString('\n')
	return !strings.HasPrefix(line, ManagedMarker)
}

// writeAtomic writes p through a temp file in the same directory (fsync,
// rename, 0644).
func writeAtomic(p string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".mirrord-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
