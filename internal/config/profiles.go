package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"
)

// Delete modes a profile may allow. Each maps to a fixed rsync token list.
const (
	DeleteNone   = "none"   // no deletion
	DeleteDuring = "during" // --delete
	DeleteAfter  = "after"  // --delete-after
	DeleteDelay  = "delay"  // --delete-delay
)

var deleteTokens = map[string][]string{
	DeleteNone:   nil,
	DeleteDuring: {"--delete"},
	DeleteAfter:  {"--delete-after"},
	DeleteDelay:  {"--delete-delay"},
}

// DeleteTokens returns the rsync tokens for a delete mode (nil for none or unknown).
func DeleteTokens(mode string) []string { return slices.Clone(deleteTokens[mode]) }

// Profile is a compiled-in, fixed rsync argv set (or the script runner).
//
// The rsync argv built from a profile is, in order:
//
//	<rsync_bin> [--exclude=<x>]... [--exclude=/<trace>] HardenFlags(Flags)... <delete tokens> Tail...
//	SafetyFlags(Flags)... --timeout=<io_timeout> [--bwlimit=<KiB>] --stats <upstream> <path>/
//
// This order reproduces the old system's build_argv (excludes first, then the
// cron flags) — see docs/adr/0001-rsync-profiles.md. Flags is the profile's
// identity (the old cron flags for legacy-*, matched by import-legacy); the
// argv gets it through HardenFlags plus SafetyFlags (ADR 0001 D6, D7).
type Profile struct {
	Name          string
	Description   string
	Script        bool     // runs Mirror.Script instead of rsync
	Flags         []string // fixed flags before the delete tokens
	Tail          []string // fixed flags after the delete tokens (e.g. --delay-updates)
	DefaultDelete string
	AllowedDelete []string
}

var profiles = map[string]Profile{
	// Profiles from docs/ARCHITECTURE.md §2 (recommended for new mirrors).
	"rsync-archive": {
		Name: "rsync-archive", Description: "package archives: delete-delay + delay-updates (atomic-ish switch)",
		Flags: []string{"-rlptH", "--safe-links"}, Tail: []string{"--delay-updates"},
		DefaultDelete: DeleteDelay, AllowedDelete: []string{DeleteDelay, DeleteAfter, DeleteNone},
	},
	"rsync-iso": {
		Name: "rsync-iso", Description: "large image trees: delete-after, no delay-updates (no double space)",
		Flags:         []string{"-rlptH", "--safe-links"},
		DefaultDelete: DeleteAfter, AllowedDelete: []string{DeleteAfter, DeleteDelay, DeleteNone},
	},
	"rsync-plain": {
		Name: "rsync-plain", Description: "small trees: plain --delete",
		Flags:         []string{"-rlpt"},
		DefaultDelete: DeleteDuring, AllowedDelete: []string{DeleteDuring, DeleteAfter, DeleteNone},
	},
	"script": {
		Name: "script", Description: "allow-listed two-stage script (ubuntu archive/releases)",
		Script: true, DefaultDelete: DeleteNone, AllowedDelete: []string{DeleteNone},
	},

	// Legacy profiles: the exact flag sets of the old root crontab (see ADR 0001).
	// They exist so the migration does not change sync semantics.
	"legacy-rhel": {
		Name: "legacy-rhel", Description: "old cron flags of almalinux/epel",
		Flags: []string{"-rlptvSH"}, Tail: []string{"--delay-updates"},
		DefaultDelete: DeleteDelay, AllowedDelete: []string{DeleteDelay, DeleteAfter},
	},
	"legacy-cloudlinux": {
		Name: "legacy-cloudlinux", Description: "old cron flags of cloudlinux/swng/plesk",
		Flags: []string{"-avH", "--numeric-ids", "--safe-links"}, Tail: []string{"--delay-updates"},
		DefaultDelete: DeleteDelay, AllowedDelete: []string{DeleteDelay, DeleteAfter},
	},
	"legacy-mariadb": {
		Name: "legacy-mariadb", Description: "old cron flags of mariadb",
		Flags: []string{"-a", "--partial"}, Tail: []string{"--delay-updates"},
		DefaultDelete: DeleteAfter, AllowedDelete: []string{DeleteAfter, DeleteDelay},
	},
	"legacy-debian": {
		Name: "legacy-debian", Description: "old cron flags of debian/raspbian/mint/manjaro/freebsd/gentoo",
		Flags: []string{"-avH", "--numeric-ids", "--partial"}, Tail: []string{"--delay-updates"},
		DefaultDelete: DeleteAfter, AllowedDelete: []string{DeleteAfter, DeleteDelay},
	},
	"legacy-partial": {
		Name: "legacy-partial", Description: "old manager flags -rlptvSH --partial (mariadb)",
		Flags:         []string{"-rlptvSH", "--partial"},
		DefaultDelete: DeleteAfter, AllowedDelete: []string{DeleteAfter, DeleteDelay},
	},
	"legacy-partial-delay": {
		Name: "legacy-partial-delay", Description: "old manager flags -rlptvSH --partial … --delay-updates (debian-security/-cd, freebsd, gentoo, alpine, mxlinux)",
		Flags: []string{"-rlptvSH", "--partial"}, Tail: []string{"--delay-updates"},
		DefaultDelete: DeleteAfter, AllowedDelete: []string{DeleteAfter, DeleteDelay},
	},
	"legacy-arch": {
		Name: "legacy-arch", Description: "old cron flags of archlinux/kali/kali-images",
		Flags:         []string{"-v", "--perms", "--recursive", "--times", "--links", "--hard-links", "--partial"},
		Tail:          []string{"--delay-updates"},
		DefaultDelete: DeleteAfter, AllowedDelete: []string{DeleteAfter, DeleteDelay},
	},
}

func (p Profile) clone() Profile {
	p.Flags = slices.Clone(p.Flags)
	p.Tail = slices.Clone(p.Tail)
	p.AllowedDelete = slices.Clone(p.AllowedDelete)
	return p
}

// HardenFlags returns flags with every rsync option that would let upstream
// content create files owned by another user or device/special files on the
// host removed (ADR 0001 D7): the agent runs rsync as root, so -a (= -rlptgoD)
// would keep upstream uids (with --numeric-ids even uid 0) and create device
// nodes. A short-option bundle has "a" expanded to "rlpt" and "o", "g", "D"
// dropped (-avH → -rlptvH); the long forms are dropped.
func HardenFlags(flags []string) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		switch {
		case f == "--archive":
			out = append(out, "-rlpt")
		case f == "--owner" || f == "--group" || f == "--devices" || f == "--specials":
			// dropped
		case shortBundleRe.MatchString(f):
			var b []byte
			add := func(c byte) {
				if !slices.Contains(b, c) {
					b = append(b, c)
				}
			}
			for i := 1; i < len(f); i++ {
				switch c := f[i]; c {
				case 'a':
					for _, x := range []byte("rlpt") {
						add(x)
					}
				case 'o', 'g', 'D':
				default:
					add(c)
				}
			}
			if len(b) > 0 {
				out = append(out, "-"+string(b))
			}
		default:
			out = append(out, f)
		}
	}
	return out
}

var shortBundleRe = regexp.MustCompile(`^-[A-Za-z]+$`)

// SafetyFlags are appended to every rsync argv after the profile's tail
// (ADR 0001 D6): --safe-links (unless flags already has it) so a symlink that
// points outside the transferred tree is never created in the public tree
// (nginx follows symlinks), and --chmod=ug-s so no setuid/setgid bit of
// upstream content reaches a file the root agent created.
func SafetyFlags(flags []string) []string {
	var out []string
	if !slices.Contains(flags, "--safe-links") {
		out = append(out, "--safe-links")
	}
	return append(out, "--chmod=ug-s")
}

// LookupProfile returns a copy of the named profile.
func LookupProfile(name string) (Profile, bool) {
	p, ok := profiles[name]
	if !ok {
		return Profile{}, false
	}
	return p.clone(), true
}

// Profiles returns copies of all profiles sorted by name.
func Profiles() []Profile {
	out := make([]Profile, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, p.clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ProfileNames returns the sorted profile names.
func ProfileNames() []string {
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Allows reports whether mode is one of the profile's delete modes.
func (p Profile) Allows(mode string) bool { return slices.Contains(p.AllowedDelete, mode) }

var (
	rsyncUpstreamRe = regexp.MustCompile(`^rsync://[A-Za-z0-9.-]+(:[0-9]+)?/[A-Za-z0-9._/~+-]*$`)
	excludeRe       = regexp.MustCompile(`^[A-Za-z0-9._*?/~\[\]-]+$`)
)

// Default values used when a field is zero (see Load).
const (
	DefaultRsyncBin  = "/usr/bin/rsync"
	DefaultTimeout   = 8 * time.Hour
	DefaultIOTimeout = 600 * time.Second
	DefaultPriority  = 9
)

// EffectiveDelete returns the mirror's delete mode (its override or the profile default).
func (m Mirror) EffectiveDelete() string {
	if m.Delete != "" {
		return m.Delete
	}
	if p, ok := profiles[m.Profile]; ok {
		return p.DefaultDelete
	}
	return ""
}

// Argv returns the exact command line for one run of m against upstream.
//
// For rsync profiles upstream must be one of m.Upstreams. For the script
// profile the result is just the script path (executed directly, with its own
// shebang) and upstream is ignored. Argv re-checks every value it emits, so it
// is safe even on a Mirror that never went through Validate.
func (m Mirror) Argv(g Global, upstream string) ([]string, error) {
	p, ok := profiles[m.Profile]
	if !ok {
		return nil, fmt.Errorf("mirror %q: unknown profile %q", m.ID, m.Profile)
	}
	if p.Script {
		if err := checkScriptPath(m.Script); err != nil {
			return nil, fmt.Errorf("mirror %q: %w", m.ID, err)
		}
		return []string{m.Script}, nil
	}
	if !slices.Contains(m.Upstreams, upstream) {
		return nil, fmt.Errorf("mirror %q: upstream %q is not configured", m.ID, upstream)
	}
	if !rsyncUpstreamRe.MatchString(upstream) {
		return nil, fmt.Errorf("mirror %q: upstream %q is not a valid rsync:// URL", m.ID, upstream)
	}
	if err := checkAbsClean(m.Path); err != nil || m.Path == "/" {
		return nil, fmt.Errorf("mirror %q: bad path %q", m.ID, m.Path)
	}
	del := m.EffectiveDelete()
	if !p.Allows(del) {
		return nil, fmt.Errorf("mirror %q: delete mode %q not allowed by profile %s (allowed: %v)", m.ID, del, p.Name, p.AllowedDelete)
	}
	bin := g.RsyncBin
	if bin == "" {
		bin = DefaultRsyncBin
	}
	if err := checkAbsClean(bin); err != nil {
		return nil, fmt.Errorf("rsync_bin: %w", err)
	}
	io := m.IOTimeout.Duration
	if io == 0 {
		io = DefaultIOTimeout
	}
	if io < time.Second || io%time.Second != 0 {
		return nil, fmt.Errorf("mirror %q: io_timeout %s must be whole seconds ≥ 1s", m.ID, FormatDuration(io))
	}

	argv := []string{bin}
	for _, x := range m.Excludes {
		if !excludeRe.MatchString(x) {
			return nil, fmt.Errorf("mirror %q: exclude %q not allowed", m.ID, x)
		}
		argv = append(argv, "--exclude="+x)
	}
	if m.Trace != nil {
		if err := checkRelClean(m.Trace.File); err != nil {
			return nil, fmt.Errorf("mirror %q: trace file: %w", m.ID, err)
		}
		argv = append(argv, "--exclude=/"+m.Trace.File)
	}
	argv = append(argv, HardenFlags(p.Flags)...)
	argv = append(argv, deleteTokens[del]...)
	argv = append(argv, p.Tail...)
	argv = append(argv, SafetyFlags(p.Flags)...)
	argv = append(argv, "--timeout="+strconv.FormatInt(int64(io/time.Second), 10))
	if m.Bwlimit < 0 {
		return nil, errors.New("negative bwlimit")
	}
	if m.Bwlimit > 0 {
		kib := (int64(m.Bwlimit) + 1023) / 1024
		argv = append(argv, "--bwlimit="+strconv.FormatInt(kib, 10))
	}
	return append(argv, "--stats", upstream, m.Path+"/"), nil
}

// ValidHostname reports whether h is a valid lowercase FQDN.
func ValidHostname(h string) bool { return checkHostname(h) == nil }

// ValidExclude reports whether x is an allowed exclude pattern.
func ValidExclude(x string) bool { return excludeRe.MatchString(x) }

// ValidRsyncUpstream reports whether u is an allowed rsync:// upstream URL.
func ValidRsyncUpstream(u string) bool { return rsyncUpstreamRe.MatchString(u) }

// ValidUUID reports whether u looks like a filesystem UUID (hex groups).
func ValidUUID(u string) bool { return len(u) <= 64 && uuidRe.MatchString(u) }
