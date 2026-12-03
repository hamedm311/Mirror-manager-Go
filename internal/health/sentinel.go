package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Walk limits.
const (
	// DefaultWalkBudget is the wall-clock budget of one sentinel search.
	DefaultWalkBudget = 20 * time.Second
	// DefaultMaxEntries caps the directory entries read by one search.
	DefaultMaxEntries = 200_000
	readChunk         = 512
)

// ErrNoSentinel means the walk finished (or ran out of budget) without
// finding any metadata file of the kind.
var ErrNoSentinel = errors.New("no sentinel found")

// skipDirs never contain repository metadata but may hold millions of files.
var skipDirs = map[string]bool{
	"pool": true, "distfiles": true, "Packages": true, "packages": true,
	"rpms": true, "RPMS": true, "SRPMS": true, "srpms": true, "debug": true,
	"indices": true, "web": true, "drpms": true, "source": true,
}

// kindSpec describes where a kind keeps its metadata. dir is the slash path
// components of the directory being read, relative to the mirror root.
type kindSpec struct {
	maxDepth int                                  // deepest directory (components below root) that is read
	match    func(dir []string, name string) bool // is dir/name a sentinel?
	leaf     func(dir []string) bool              // do not descend below dir (nil = always descend)
	enter    func(dir []string, name string) bool // descend into dir/name? (nil = yes)
}

func last(dir []string, back int) string {
	if len(dir) < back {
		return ""
	}
	return dir[len(dir)-back]
}

var kinds = map[string]kindSpec{
	// dists/<suite>/InRelease|Release; e.g. repo/11.8/ubuntu/dists/noble.
	"apt": {
		maxDepth: 7,
		match: func(dir []string, name string) bool {
			return last(dir, 2) == "dists" && (name == "InRelease" || name == "Release")
		},
		leaf: func(dir []string) bool { return last(dir, 2) == "dists" },
	},
	// <repo>/repodata/repomd.xml with the repository root at most 4 levels
	// below the mirror root (e.g. 9.4/BaseOS/x86_64/os).
	"yum": {
		maxDepth: 5,
		match: func(dir []string, name string) bool {
			return last(dir, 1) == "repodata" && name == "repomd.xml"
		},
		leaf: func(dir []string) bool { return last(dir, 1) == "repodata" },
	},
	// <repo>/os/<arch>/<repo>.db (arch), <branch>/<repo>/<arch>/<repo>.db (manjaro).
	"pacman": {
		maxDepth: 4,
		match: func(dir []string, name string) bool {
			return len(dir) > 0 && len(name) > 3 && strings.HasSuffix(name, ".db")
		},
	},
	"bsd": {
		maxDepth: 4,
		match: func(dir []string, name string) bool {
			return name == "TIMESTAMP" || name == "timestamp" || name == "ls-lR.gz" ||
				strings.HasPrefix(name, "CHECKSUM.SHA256") || strings.HasPrefix(name, "CHECKSUM.SHA512")
		},
	},
	// metadata/timestamp.chk (portage tree), timestamp.x / timestamp.mirmon (distfiles mirrors).
	"gentoo": {
		maxDepth: 1,
		enter:    func(dir []string, name string) bool { return name == "metadata" },
		match: func(dir []string, name string) bool {
			switch name {
			case "timestamp.chk", "timestamp.x", "timestamp.mirmon":
				return true
			}
			return false
		},
	},
	// No layout known: the old system's fallback file set (validators.py
	// generic), plus common top-level timestamp files. A configured
	// health.sentinel always wins.
	"generic": {
		maxDepth: 4,
		match: func(dir []string, name string) bool {
			switch name {
			case "InRelease", "Release", "repomd.xml", "SHA256SUMS", "sha256sum.txt",
				"ls-lR.gz", "MANIFEST", "last-updated", "lastupdate", "TIMESTAMP":
				return true
			}
			return len(name) > 3 && strings.HasSuffix(name, ".db")
		},
	},
	"iso": {
		maxDepth: 4,
		match: func(dir []string, name string) bool {
			switch name {
			case "SHA256SUMS", "SHA512SUMS", "sha256sum.txt", "SHA256SUMS.txt":
				return true
			}
			return strings.HasPrefix(name, "CHECKSUM")
		},
	},
}

// Sentinel is a local metadata file.
type Sentinel struct {
	Rel   string    // slash path relative to the mirror root
	Mtime time.Time // of the file (symlinks followed)
	Size  int64
}

// WalkOptions bound a sentinel search; zero values mean the defaults.
type WalkOptions struct {
	Budget     time.Duration
	MaxEntries int
	MaxDepth   int // overrides the kind's depth limit when > 0
}

// WalkStats describes a finished search.
type WalkStats struct {
	Dirs, Entries int
	Truncated     string // non-empty when a limit stopped the search early
}

// FindSentinel returns the newest sentinel of kind below root. A non-empty
// configured path (relative to root) is used as is. When a limit stops the
// walk, the best sentinel found so far is returned with stats.Truncated set.
func FindSentinel(ctx context.Context, root, kind, configured string, o WalkOptions) (Sentinel, WalkStats, error) {
	if configured != "" {
		s, err := statSentinel(root, configured)
		return s, WalkStats{}, err
	}
	spec, ok := kinds[kind]
	if !ok {
		return Sentinel{}, WalkStats{}, fmt.Errorf("health kind %q needs a configured sentinel", kind)
	}
	if o.Budget <= 0 {
		o.Budget = DefaultWalkBudget
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = DefaultMaxEntries
	}
	if o.MaxDepth > 0 {
		spec.maxDepth = o.MaxDepth
	}
	w := walker{ctx: ctx, root: root, spec: spec, opts: o, deadline: time.Now().Add(o.Budget)}
	w.walk()
	if w.best.Rel == "" {
		if w.stats.Truncated != "" {
			return Sentinel{}, w.stats, fmt.Errorf("%w (search stopped: %s)", ErrNoSentinel, w.stats.Truncated)
		}
		if w.rootErr != nil {
			return Sentinel{}, w.stats, w.rootErr
		}
		return Sentinel{}, w.stats, ErrNoSentinel
	}
	return w.best, w.stats, nil
}

func statSentinel(root, rel string) (Sentinel, error) {
	rel = path.Clean(filepath.ToSlash(rel))
	if rel == "." || strings.HasPrefix(rel, "/") || rel == ".." || strings.HasPrefix(rel, "../") {
		return Sentinel{}, fmt.Errorf("sentinel %q must be a relative path inside the mirror", rel)
	}
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return Sentinel{}, fmt.Errorf("sentinel %s: %w", rel, err)
	}
	if !fi.Mode().IsRegular() {
		return Sentinel{}, fmt.Errorf("sentinel %s is not a regular file", rel)
	}
	return Sentinel{Rel: rel, Mtime: fi.ModTime(), Size: fi.Size()}, nil
}

type walker struct {
	ctx      context.Context
	root     string
	spec     kindSpec
	opts     WalkOptions
	deadline time.Time
	best     Sentinel
	stats    WalkStats
	rootErr  error
}

func (w *walker) stop() bool {
	if w.stats.Truncated != "" {
		return true
	}
	switch {
	case w.ctx.Err() != nil:
		w.stats.Truncated = "cancelled"
	case time.Now().After(w.deadline):
		w.stats.Truncated = "time budget " + w.opts.Budget.String() + " exhausted"
	case w.stats.Entries >= w.opts.MaxEntries:
		w.stats.Truncated = fmt.Sprintf("entry cap %d reached", w.opts.MaxEntries)
	}
	return w.stats.Truncated != ""
}

// walk is a depth-first search with an explicit stack. Directory entries
// are read in chunks so a huge directory costs bounded memory and the
// limits are checked while reading it. Symlinked directories are never
// followed (loops, other filesystems); matching files are stat'ed through
// symlinks (pacman's core.db → core.db.tar.gz).
func (w *walker) walk() {
	stack := [][]string{{}}
	for len(stack) > 0 && !w.stop() {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		subdirs := w.readDir(dir)
		// Push in reverse so the walk visits names in directory order.
		for i := len(subdirs) - 1; i >= 0; i-- {
			stack = append(stack, subdirs[i])
		}
	}
}

func (w *walker) readDir(dir []string) (subdirs [][]string) {
	abs := filepath.Join(append([]string{w.root}, dir...)...)
	f, err := os.Open(abs)
	if err != nil {
		if len(dir) == 0 {
			w.rootErr = fmt.Errorf("read mirror root: %w", err)
		}
		return nil
	}
	defer f.Close()
	w.stats.Dirs++
	descend := len(dir) < w.spec.maxDepth && (w.spec.leaf == nil || !w.spec.leaf(dir))
	for !w.stop() {
		ents, err := f.ReadDir(readChunk)
		w.stats.Entries += len(ents)
		for _, e := range ents {
			name := e.Name()
			switch {
			case e.IsDir():
				if descend && !skipDirs[name] && !strings.HasPrefix(name, ".") &&
					(w.spec.enter == nil || w.spec.enter(dir, name)) {
					subdirs = append(subdirs, append(slices.Clip(dir), name))
				}
			case e.Type().IsRegular() || e.Type()&fs.ModeSymlink != 0:
				if w.spec.match(dir, name) {
					w.consider(abs, dir, name)
				}
			}
		}
		if err != nil { // io.EOF or a read error: either way this directory is done
			if !errors.Is(err, io.EOF) && len(dir) == 0 {
				w.rootErr = fmt.Errorf("read mirror root: %w", err)
			}
			break
		}
	}
	return subdirs
}

func (w *walker) consider(absDir string, dir []string, name string) {
	fi, err := os.Stat(filepath.Join(absDir, name))
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	if w.best.Rel == "" || fi.ModTime().After(w.best.Mtime) {
		w.best = Sentinel{Rel: path.Join(append(slices.Clip(dir), name)...), Mtime: fi.ModTime(), Size: fi.Size()}
	}
}
