package config

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Documented, intentional differences between the old argv and mirrord's
// (docs/adr/0001-rsync-profiles.md). Each golden task lists exactly the
// differences that apply to it; any other difference fails the test.
const (
	diffDestSlash    = "D1-dest-slash"    // destination gets a trailing "/"
	diffTimeout      = "D2-timeout"       // --timeout=600 added (old cron had none)
	diffDaemonURL    = "D3-daemon-url"    // host::module written as rsync://host/module
	diffTraceExclude = "D4-trace-exclude" // --exclude=/<trace> protects the trace file
	diffScriptExec   = "D5-script-exec"   // script executed directly, not via /bin/sh
	diffSafety       = "D6-safety"        // --safe-links (if missing) and --chmod=ug-s added
	diffNoOwner      = "D7-no-owner"      // -a → -rlpt: no owner/group/devices as root
)

var goldenDiffs = map[string][]string{
	"ubuntu":          {diffScriptExec},
	"ubuntu-releases": {diffScriptExec},
	"almalinux":       {diffDestSlash, diffTimeout, diffSafety},
	"epel":            {diffDestSlash, diffTimeout, diffSafety},
	"cloudlinux":      {diffDestSlash, diffTimeout, diffSafety, diffNoOwner},
	"cloudlinux-swng": {diffDestSlash, diffTimeout, diffSafety, diffNoOwner},
	"plesk-linux":     {diffDestSlash, diffTimeout, diffSafety, diffNoOwner},
	"plesk-win":       {diffDestSlash, diffTimeout, diffSafety, diffNoOwner},
	"mariadb":         {diffDestSlash, diffTimeout, diffDaemonURL, diffSafety, diffNoOwner},
	"debian":          {diffDestSlash, diffTraceExclude, diffSafety, diffNoOwner},
	"debian-security": {diffDestSlash, diffSafety, diffNoOwner},
	"debian-cd":       {diffDestSlash, diffSafety, diffNoOwner},
	"linuxmint":       {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"linuxmint-iso":   {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"raspbian":        {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"manjaro":         {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"freebsd":         {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"gentoo":          {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"gentoo-portage":  {diffDestSlash, diffDaemonURL, diffSafety, diffNoOwner},
	"archlinux":       {diffDestSlash, diffTimeout, diffSafety},
	"kali":            {diffDestSlash, diffTimeout, diffDaemonURL, diffSafety},
	"kali-images":     {diffDestSlash, diffTimeout, diffDaemonURL, diffSafety},
}

var daemonSrc = regexp.MustCompile(`^([A-Za-z0-9.-]+)::(.*)$`)

// applyDiffs turns an old argv into the argv mirrord is expected to build.
func applyDiffs(t *testing.T, m Mirror, old []string, diffs []string) []string {
	t.Helper()
	a := slices.Clone(old)
	for _, d := range diffs {
		switch d {
		case diffScriptExec:
			if len(a) != 2 || a[0] != "/bin/sh" {
				t.Fatalf("%s: %s on non-script argv %q", m.ID, d, old)
			}
			a = a[1:]
		case diffDestSlash:
			a[len(a)-1] += "/"
		case diffTimeout:
			if slices.ContainsFunc(a, func(s string) bool { return strings.HasPrefix(s, "--timeout=") }) {
				t.Fatalf("%s: %s but old argv already has --timeout", m.ID, d)
			}
			i := slices.Index(a, "--stats")
			a = slices.Insert(a, i, "--timeout=600")
		case diffDaemonURL:
			src := a[len(a)-2]
			mm := daemonSrc.FindStringSubmatch(src)
			if mm == nil {
				t.Fatalf("%s: %s but source %q is not host::module", m.ID, d, src)
			}
			a[len(a)-2] = "rsync://" + mm[1] + "/" + mm[2]
		case diffTraceExclude:
			i := 1
			for i < len(a) && strings.HasPrefix(a[i], "--exclude=") {
				i++
			}
			a = slices.Insert(a, i, "--exclude=/"+m.Trace.File)
		case diffNoOwner:
			changed := false
			for i := 1; i < len(a)-2; i++ {
				switch a[i] {
				case "-a":
					a[i], changed = "-rlpt", true
				case "-avH":
					a[i], changed = "-rlptvH", true
				}
			}
			if !changed {
				t.Fatalf("%s: %s but old argv has no -a", m.ID, d)
			}
		case diffSafety:
			// Inserted after the profile tail, before --timeout/--bwlimit/--stats.
			at := slices.IndexFunc(a, func(s string) bool {
				return strings.HasPrefix(s, "--timeout=") || strings.HasPrefix(s, "--bwlimit=") || s == "--stats"
			})
			add := []string{"--chmod=ug-s"}
			if !slices.Contains(a, "--safe-links") {
				add = append([]string{"--safe-links"}, add...)
			}
			a = slices.Insert(a, at, add...)
		default:
			t.Fatalf("unknown diff %s", d)
		}
	}
	return a
}

func TestGoldenLegacyArgv(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy_argv.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]struct {
		Argv       []string `json:"argv"`
		LegacyLock *string  `json:"legacy_lock"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden) != 22 {
		t.Fatalf("golden has %d tasks, want 22", len(golden))
	}
	c, err := Load(exampleDir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for name, g := range golden {
		t.Run(name, func(t *testing.T) {
			m, ok := c.MirrorByID(name)
			if !ok {
				t.Fatalf("deploy/examples has no mirror %q", name)
			}
			seen[name] = true
			diffs, ok := goldenDiffs[name]
			if !ok {
				t.Fatalf("no documented diff list for %q", name)
			}
			up := ""
			if len(m.Upstreams) > 0 {
				up = m.Upstreams[0]
			}
			got, err := m.Argv(c.Global, up)
			if err != nil {
				t.Fatal(err)
			}
			want := applyDiffs(t, m, g.Argv, diffs)
			if !slices.Equal(got, want) {
				t.Errorf("argv mismatch\n old: %q\nwant: %q\n got: %q", g.Argv, want, got)
			}
			wantLock := ""
			if g.LegacyLock != nil {
				wantLock = *g.LegacyLock
			}
			if m.LegacyLock != wantLock {
				t.Errorf("legacy_lock = %q, old = %q", m.LegacyLock, wantLock)
			}
		})
	}
	for _, m := range c.Mirrors {
		if !seen[m.ID] {
			t.Errorf("example mirror %q is not one of the old 22 tasks", m.ID)
		}
	}
}

func TestArgv(t *testing.T) {
	g := Global{RsyncBin: "/opt/rsync"}
	base := Mirror{
		ID: "m", Path: "/mnt2/m", Profile: "rsync-archive",
		Upstreams: []string{"rsync://a.example.com/m/", "rsync://b.example.com:8873/m/"},
	}
	tests := []struct {
		name    string
		mutate  func(m *Mirror)
		up      string
		want    []string
		wantErr string
	}{
		{"archive defaults", nil, "rsync://a.example.com/m/",
			[]string{"/opt/rsync", "-rlptH", "--safe-links", "--delete-delay", "--delay-updates", "--chmod=ug-s", "--timeout=600", "--stats", "rsync://a.example.com/m/", "/mnt2/m/"}, ""},
		{"iso", func(m *Mirror) { m.Profile = "rsync-iso" }, "rsync://b.example.com:8873/m/",
			[]string{"/opt/rsync", "-rlptH", "--safe-links", "--delete-after", "--chmod=ug-s", "--timeout=600", "--stats", "rsync://b.example.com:8873/m/", "/mnt2/m/"}, ""},
		{"plain", func(m *Mirror) { m.Profile = "rsync-plain" }, "rsync://a.example.com/m/",
			[]string{"/opt/rsync", "-rlpt", "--delete", "--safe-links", "--chmod=ug-s", "--timeout=600", "--stats", "rsync://a.example.com/m/", "/mnt2/m/"}, ""},
		{"delete none override", func(m *Mirror) { m.Delete = DeleteNone }, "rsync://a.example.com/m/",
			[]string{"/opt/rsync", "-rlptH", "--safe-links", "--delay-updates", "--chmod=ug-s", "--timeout=600", "--stats", "rsync://a.example.com/m/", "/mnt2/m/"}, ""},
		{"excludes trace bwlimit io_timeout", func(m *Mirror) {
			m.Excludes = []string{".~tmp~", "*.iso"}
			m.Trace = &Trace{File: "project/trace/h.example.com", Hostname: "h.example.com"}
			m.Bwlimit = 10 << 20
			m.IOTimeout.Duration = 300e9
		}, "rsync://a.example.com/m/",
			[]string{"/opt/rsync", "--exclude=.~tmp~", "--exclude=*.iso", "--exclude=/project/trace/h.example.com", "-rlptH", "--safe-links", "--delete-delay", "--delay-updates", "--chmod=ug-s", "--timeout=300", "--bwlimit=10240", "--stats", "rsync://a.example.com/m/", "/mnt2/m/"}, ""},
		{"bwlimit rounds up to KiB", func(m *Mirror) { m.Bwlimit = 1500 }, "rsync://a.example.com/m/",
			[]string{"/opt/rsync", "-rlptH", "--safe-links", "--delete-delay", "--delay-updates", "--chmod=ug-s", "--timeout=600", "--bwlimit=2", "--stats", "rsync://a.example.com/m/", "/mnt2/m/"}, ""},
		{"script", func(m *Mirror) { m.Profile = "script"; m.Script = "/etc/mirrord/scripts/x.sh" }, "",
			[]string{"/etc/mirrord/scripts/x.sh"}, ""},
		{"script outside allow-list", func(m *Mirror) { m.Profile = "script"; m.Script = "/tmp/x.sh" }, "", nil, "not under an allowed directory"},
		{"unknown upstream", nil, "rsync://evil.example.com/m/", nil, "not configured"},
		{"invalid upstream even if configured", func(m *Mirror) { m.Upstreams = []string{"a.example.com::m"} }, "a.example.com::m", nil, "not a valid rsync"},
		{"unknown profile", func(m *Mirror) { m.Profile = "x" }, "rsync://a.example.com/m/", nil, "unknown profile"},
		{"bad delete", func(m *Mirror) { m.Delete = DeleteDuring }, "rsync://a.example.com/m/", nil, "not allowed by profile"},
		{"bad exclude", func(m *Mirror) { m.Excludes = []string{"x y"} }, "rsync://a.example.com/m/", nil, "exclude"},
		{"trace escape", func(m *Mirror) { m.Trace = &Trace{File: "../x"} }, "rsync://a.example.com/m/", nil, "trace"},
		{"root path", func(m *Mirror) { m.Path = "/" }, "rsync://a.example.com/m/", nil, "bad path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := base
			m.Upstreams = slices.Clone(base.Upstreams)
			if tt.mutate != nil {
				tt.mutate(&m)
			}
			got, err := m.Argv(g, tt.up)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("argv\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

// TestHardening: no profile lets upstream content create setuid/setgid,
// foreign-owned, device or escaping-symlink entries (ADR 0001 D6/D7).
func TestHardening(t *testing.T) {
	for _, tt := range []struct{ in, want []string }{
		{[]string{"-a", "--partial"}, []string{"-rlpt", "--partial"}},
		{[]string{"-avH", "--numeric-ids"}, []string{"-rlptvH", "--numeric-ids"}},
		{[]string{"-rlptgoDvSH"}, []string{"-rlptvSH"}},
		{[]string{"-o", "--archive", "--owner", "--group", "--devices", "--specials", "-v"}, []string{"-rlpt", "-v"}},
		{[]string{"-v", "--perms", "--links"}, []string{"-v", "--perms", "--links"}},
	} {
		if got := HardenFlags(tt.in); !slices.Equal(got, tt.want) {
			t.Errorf("HardenFlags(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	g := Global{RsyncBin: "/usr/bin/rsync"}
	for _, p := range Profiles() {
		if p.Script {
			continue
		}
		m := Mirror{ID: "m", Path: "/mnt2/m", Profile: p.Name, Upstreams: []string{"rsync://a.example.com/m/"}}
		argv, err := m.Argv(g, m.Upstreams[0])
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		if n := slices.Index(argv, "--safe-links"); n < 0 || slices.Index(argv[n+1:], "--safe-links") >= 0 {
			t.Errorf("%s: want exactly one --safe-links: %q", p.Name, argv)
		}
		if !slices.Contains(argv, "--chmod=ug-s") {
			t.Errorf("%s: no --chmod=ug-s: %q", p.Name, argv)
		}
		for _, a := range argv[1 : len(argv)-2] {
			if a == "--archive" || a == "--owner" || a == "--group" || a == "--devices" || a == "--specials" ||
				(shortBundleRe.MatchString(a) && strings.ContainsAny(a, "aogD")) {
				t.Errorf("%s: unsafe flag %q in %q", p.Name, a, argv)
			}
		}
	}
}

// TestArchitectureProfiles pins the three profiles named in ARCHITECTURE.md §2.
func TestArchitectureProfiles(t *testing.T) {
	want := map[string][]string{
		"rsync-archive": {"-rlptH", "--safe-links", "--delete-delay", "--delay-updates"},
		"rsync-iso":     {"-rlptH", "--safe-links", "--delete-after"},
		"rsync-plain":   {"-rlpt", "--delete"},
	}
	for name, w := range want {
		p, ok := LookupProfile(name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		got := append(append(slices.Clone(p.Flags), DeleteTokens(p.DefaultDelete)...), p.Tail...)
		if !slices.Equal(got, w) {
			t.Errorf("%s = %q, want %q", name, got, w)
		}
	}
	p, _ := LookupProfile("rsync-archive")
	p.Flags[0] = "--rsh=sh" // callers get copies
	if q, _ := LookupProfile("rsync-archive"); q.Flags[0] != "-rlptH" {
		t.Error("LookupProfile leaks the internal slice")
	}
}
