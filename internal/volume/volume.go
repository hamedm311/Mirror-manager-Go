package volume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// Preflight failure kinds; match with errors.Is.
var (
	ErrOutsideVolume   = errors.New("destination is outside the volume")
	ErrNotMounted      = errors.New("volume is not mounted")
	ErrWrongFilesystem = errors.New("wrong filesystem")
	ErrDestMissing     = errors.New("destination and its parent do not exist")
	ErrLowSpace        = errors.New("not enough free space")
)

// Error is a preflight or sampling failure.
type Error struct {
	Kind   error  // one of the Err* sentinels above
	Volume string // volume id
	Path   string // path the check was about
	Detail string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("volume %s: %v: %s", e.Volume, e.Kind, e.Path)
	if e.Detail != "" {
		s += " (" + e.Detail + ")"
	}
	return s
}

func (e *Error) Unwrap() error { return e.Kind }

// Space is the size of a filesystem in bytes. Free is what an unprivileged
// writer can use (f_bavail), deliberately ignoring root-reserved blocks.
type Space struct {
	Total uint64
	Free  uint64
}

// Inspector reads mount tables and filesystem sizes. Fields are injectable for
// tests; New returns one wired to the real system.
type Inspector struct {
	MountInfoPath string                           // default /proc/self/mountinfo
	ByUUIDDir     string                           // default /dev/disk/by-uuid
	Statfs        func(path string) (Space, error) // default statfs(2)
}

// New returns an Inspector for the running system.
func New() *Inspector {
	return &Inspector{MountInfoPath: "/proc/self/mountinfo", ByUUIDDir: "/dev/disk/by-uuid", Statfs: statfs}
}

var defaultInspector = New()

// Preflight checks dest against vol on the running system.
func Preflight(vol config.Volume, dest string) error { return defaultInspector.Preflight(vol, dest) }

// TakeSample samples vol on the running system.
func TakeSample(vol config.Volume) Sample { return defaultInspector.Sample(vol) }

func statfs(path string) (Space, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return Space{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	bs := uint64(st.Frsize)
	if bs == 0 {
		bs = uint64(st.Bsize)
	}
	return Space{Total: st.Blocks * bs, Free: st.Bavail * bs}, nil
}

// Mounts returns the parsed mount table.
func (in *Inspector) Mounts() ([]Mount, error) { return readMountInfo(in.MountInfoPath) }

// UUIDOf returns the filesystem UUID of mount m by scanning ByUUIDDir for a
// symlink that resolves to m's source device (by path, or by block device
// major:minor). It returns "" and no error when no entry matches (e.g. tmpfs).
func (in *Inspector) UUIDOf(m Mount) (string, error) {
	ents, err := os.ReadDir(in.ByUUIDDir)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", in.ByUUIDDir, err)
	}
	src := m.Source
	if strings.HasPrefix(src, "/") {
		if r, err := filepath.EvalSymlinks(src); err == nil {
			src = r
		}
	}
	for _, e := range ents {
		link := filepath.Join(in.ByUUIDDir, e.Name())
		target, err := os.Readlink(link)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(in.ByUUIDDir, target)
		}
		target = filepath.Clean(target)
		if r, err := filepath.EvalSymlinks(target); err == nil {
			target = r
		}
		if target == filepath.Clean(src) || sameDevice(target, m.MajMin) {
			return e.Name(), nil
		}
	}
	return "", nil
}

// sameDevice reports whether path is a block device whose major:minor equals majmin.
func sameDevice(path, majmin string) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return false
	}
	return fmt.Sprintf("%d:%d", unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev))) == majmin
}

// volumeMount resolves vol.Mount and finds its mountinfo entry.
func (in *Inspector) volumeMount(vol config.Volume, mounts []Mount) (string, Mount, error) {
	mount := filepath.Clean(vol.Mount)
	real, err := filepath.EvalSymlinks(mount)
	if err != nil {
		return "", Mount{}, &Error{Kind: ErrNotMounted, Volume: vol.ID, Path: mount, Detail: err.Error()}
	}
	m, ok := MountAt(mounts, real)
	if !ok {
		return "", Mount{}, &Error{Kind: ErrNotMounted, Volume: vol.ID, Path: mount, Detail: "no entry in mountinfo; directory is on the parent filesystem"}
	}
	return real, m, nil
}

// checkUUID verifies the configured UUID (if any) of the mounted filesystem.
func (in *Inspector) checkUUID(vol config.Volume, m Mount) error {
	if vol.UUID == "" {
		return nil
	}
	got, err := in.UUIDOf(m)
	if err != nil {
		return &Error{Kind: ErrWrongFilesystem, Volume: vol.ID, Path: m.MountPoint, Detail: "cannot resolve uuid: " + err.Error()}
	}
	if got == "" {
		return &Error{Kind: ErrWrongFilesystem, Volume: vol.ID, Path: m.MountPoint,
			Detail: fmt.Sprintf("no uuid found for source %s (%s), want %s", m.Source, m.MajMin, vol.UUID)}
	}
	if !strings.EqualFold(got, vol.UUID) {
		return &Error{Kind: ErrWrongFilesystem, Volume: vol.ID, Path: m.MountPoint,
			Detail: fmt.Sprintf("uuid %s mounted (source %s), want %s", got, m.Source, vol.UUID)}
	}
	return nil
}

// Preflight verifies that a sync may write to dest on vol:
//  1. dest and vol.Mount are absolute and dest is strictly below vol.Mount;
//  2. vol.Mount is a mountpoint listed in mountinfo (not a bare directory);
//  3. the mounted filesystem has vol.UUID when one is configured;
//  4. dest exists, or its parent does (first sync); after resolving symlinks
//     it is still below the mount and no other filesystem is mounted between
//     the volume mountpoint and dest;
//  5. the filesystem has at least vol.MinFree bytes free.
func (in *Inspector) Preflight(vol config.Volume, dest string) error {
	if !filepath.IsAbs(vol.Mount) || !filepath.IsAbs(dest) {
		return &Error{Kind: ErrOutsideVolume, Volume: vol.ID, Path: dest, Detail: "mount and destination must be absolute"}
	}
	mount, d := filepath.Clean(vol.Mount), filepath.Clean(dest)
	if d == mount || !within(d, mount) {
		return &Error{Kind: ErrOutsideVolume, Volume: vol.ID, Path: d, Detail: "must be below " + mount}
	}
	mounts, err := in.Mounts()
	if err != nil {
		return &Error{Kind: ErrNotMounted, Volume: vol.ID, Path: mount, Detail: err.Error()}
	}
	realMount, m, err := in.volumeMount(vol, mounts)
	if err != nil {
		return err
	}
	if err := in.checkUUID(vol, m); err != nil {
		return err
	}

	realDest, err := resolveDest(d)
	if err != nil {
		return &Error{Kind: ErrDestMissing, Volume: vol.ID, Path: d, Detail: err.Error()}
	}
	if realDest == realMount || !within(realDest, realMount) {
		return &Error{Kind: ErrOutsideVolume, Volume: vol.ID, Path: d, Detail: "resolves to " + realDest}
	}
	if dm, ok := MountOf(mounts, realDest); !ok || dm.MountPoint != realMount {
		return &Error{Kind: ErrWrongFilesystem, Volume: vol.ID, Path: d,
			Detail: fmt.Sprintf("destination is on %s (%s), not on %s", dm.MountPoint, dm.Source, realMount)}
	}

	sp, err := in.Statfs(realMount)
	if err != nil {
		return &Error{Kind: ErrNotMounted, Volume: vol.ID, Path: realMount, Detail: err.Error()}
	}
	if vol.MinFree > 0 && sp.Free < uint64(vol.MinFree) {
		return &Error{Kind: ErrLowSpace, Volume: vol.ID, Path: realMount,
			Detail: fmt.Sprintf("%d bytes free, need %d", sp.Free, int64(vol.MinFree))}
	}
	return nil
}

// resolveDest resolves symlinks in d. If d does not exist yet, its parent
// must; the final element is then appended unresolved.
func resolveDest(d string) (string, error) {
	r, err := filepath.EvalSymlinks(d)
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, lerr := os.Lstat(d); lerr == nil {
		return "", fmt.Errorf("dangling symlink: %w", err)
	}
	parent, perr := filepath.EvalSymlinks(filepath.Dir(d))
	if perr != nil {
		return "", perr
	}
	return filepath.Join(parent, filepath.Base(d)), nil
}

// Usage levels of a Sample.
const (
	LevelOK   = "ok"
	LevelWarn = "warn"
	LevelCrit = "crit"
)

// Sample is a monitoring snapshot of a volume.
type Sample struct {
	VolumeID string
	Mount    string
	UUID     string // UUID found on the mounted filesystem ("" if unknown)
	Mounted  bool
	OK       bool    // mounted, identity verified, free >= MinFree
	Level    string  // ok|warn|crit from WarnPct/CritPct (crit when not OK)
	UsedPct  float64 // 0..100
	Total    uint64
	Free     uint64
	Detail   string
	Err      error // the failure behind !OK, an *Error
	// MissingOpts lists the hardening mount options (nosuid, nodev) the
	// mounted volume lacks. Mirror trees hold upstream content written by
	// the root agent, so a volume should be mounted nosuid,nodev (RUNBOOK);
	// this is reported, not enforced.
	MissingOpts []string
}

// HardeningOptions are the mount options every volume should have.
var HardeningOptions = []string{"nosuid", "nodev"}

// MissingMountOptions returns the HardeningOptions absent from the per-mount
// options of m (mountinfo field 6, e.g. "rw,nosuid,nodev,relatime").
func MissingMountOptions(m Mount) []string {
	have := strings.Split(m.Options, ",")
	var out []string
	for _, o := range HardeningOptions {
		if !slices.Contains(have, o) {
			out = append(out, o)
		}
	}
	return out
}

// Sample inspects vol for monitoring. Sizes are reported only when the volume
// is mounted (statfs of a bare directory would describe the root filesystem).
func (in *Inspector) Sample(vol config.Volume) Sample {
	s := Sample{VolumeID: vol.ID, Mount: vol.Mount, Level: LevelCrit}
	fail := func(err error) Sample {
		s.Err = err
		var e *Error
		if errors.As(err, &e) {
			s.Detail = fmt.Sprintf("%v: %s", e.Kind, e.Detail)
		} else {
			s.Detail = err.Error()
		}
		return s
	}
	mounts, err := in.Mounts()
	if err != nil {
		return fail(&Error{Kind: ErrNotMounted, Volume: vol.ID, Path: vol.Mount, Detail: err.Error()})
	}
	realMount, m, err := in.volumeMount(vol, mounts)
	if err != nil {
		return fail(err)
	}
	s.Mounted = true
	s.MissingOpts = MissingMountOptions(m)
	if u, err := in.UUIDOf(m); err == nil {
		s.UUID = u
	}
	sp, err := in.Statfs(realMount)
	if err != nil {
		return fail(&Error{Kind: ErrNotMounted, Volume: vol.ID, Path: realMount, Detail: err.Error()})
	}
	s.Total, s.Free = sp.Total, sp.Free
	if sp.Total > 0 {
		s.UsedPct = float64(sp.Total-min(sp.Free, sp.Total)) * 100 / float64(sp.Total)
	}
	if err := in.checkUUID(vol, m); err != nil {
		return fail(err)
	}
	if vol.MinFree > 0 && sp.Free < uint64(vol.MinFree) {
		return fail(&Error{Kind: ErrLowSpace, Volume: vol.ID, Path: realMount,
			Detail: fmt.Sprintf("%d bytes free, need %d", sp.Free, int64(vol.MinFree))})
	}
	s.OK = true
	warn, crit := vol.WarnPct, vol.CritPct
	if warn <= 0 {
		warn = 85
	}
	if crit <= 0 {
		crit = 92
	}
	switch {
	case s.UsedPct >= float64(crit):
		s.Level = LevelCrit
	case s.UsedPct >= float64(warn):
		s.Level = LevelWarn
	default:
		s.Level = LevelOK
	}
	return s
}
