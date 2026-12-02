package site

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var testRepos = []SetupRepo{
	{Distro: "ubuntu", Path: "/ubuntu/", Arches: []string{"x86_64"}},
	{Distro: "debian", Path: "/debian/", Arches: []string{"x86_64", "aarch64"}},
	{Distro: "debian-security", Path: "/debian-security/", Arches: []string{"x86_64", "aarch64"}},
	{Distro: "linuxmint", Path: "/linuxmint/", Arches: []string{"x86_64"}},
	{Distro: "almalinux", Path: "/almalinux/", Arches: []string{"x86_64", "aarch64"}},
	{Distro: "epel", Path: "/epel/", Arches: []string{"x86_64"}},
	{Distro: "archlinux", Path: "/archlinux/", Arches: []string{"x86_64"}},
	{Distro: "alpine", Path: "/alpine/", Arches: []string{"x86_64"}},
	{Distro: "kali", Path: "/kali/", Arches: []string{"x86_64"}},
}

func renderTestSetup(t *testing.T) string {
	t.Helper()
	b, err := RenderSetup("https://mirror.example.com", "2.0.0", testRepos)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSetupSyntax(t *testing.T) {
	p := renderTestSetup(t)
	out, err := exec.Command("/bin/sh", "-n", p).CombinedOutput()
	if err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	if _, err := exec.LookPath("dash"); err == nil {
		if out, err := exec.Command("dash", "-n", p).CombinedOutput(); err != nil {
			t.Fatalf("dash -n: %v\n%s", err, out)
		}
	}
}

func TestRenderSetupRejects(t *testing.T) {
	cases := []struct {
		name  string
		base  string
		repos []SetupRepo
	}{
		{"quote in base", "https://x.example.com/'$(id)'", nil},
		{"trailing slash", "https://x.example.com/", nil},
		{"http", "http://x.example.com", nil},
		{"bad distro", "https://x.example.com", []SetupRepo{{Distro: "gentoo", Path: "/g/"}}},
		{"injected path", "https://x.example.com", []SetupRepo{{Distro: "ubuntu", Path: "/u'; rm -rf /; '/"}}},
		{"bad arch", "https://x.example.com", []SetupRepo{{Distro: "ubuntu", Path: "/u/", Arches: []string{"x86_64'"}}}},
		{"duplicate", "https://x.example.com", []SetupRepo{{Distro: "ubuntu", Path: "/u/"}, {Distro: "ubuntu", Path: "/v/"}}},
	}
	for _, c := range cases {
		if _, err := RenderSetup(c.base, "1.0.0", c.repos); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

// fakeRoot builds a ROOT with os-release, keyrings and existing files.
func fakeRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func runSetup(t *testing.T, script, root, arch string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "ROOT=" + root, "SETUP_ARCH=" + arch, "TMPDIR=" + t.TempDir()}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

const (
	ubuntuKey = "/usr/share/keyrings/ubuntu-archive-keyring.gpg"
	debianKey = "/usr/share/keyrings/debian-archive-keyring.gpg"
	mintKey   = "/usr/share/keyrings/linuxmint-keyring.gpg"
)

func TestSetupDryRun(t *testing.T) {
	script := renderTestSetup(t)
	cases := []struct {
		name    string
		files   map[string]string
		arch    string
		args    []string
		want    []string
		wantErr string
	}{
		{"ubuntu", map[string]string{"etc/os-release": "ID=ubuntu\nVERSION_CODENAME=noble\n", ubuntuKey[1:]: "k"}, "x86_64", nil,
			[]string{"would write /etc/apt/sources.list.d/ubuntu.sources", "URIs: https://mirror.example.com/ubuntu/",
				"Suites: noble noble-updates noble-backports noble-security", "Signed-By: " + ubuntuKey}, ""},
		{"ubuntu arm64 refused", map[string]string{"etc/os-release": "ID=ubuntu\nVERSION_CODENAME=noble\n", ubuntuKey[1:]: "k"}, "aarch64", nil,
			nil, "ports.ubuntu.com"},
		{"ubuntu without keyring", map[string]string{"etc/os-release": "ID=ubuntu\nVERSION_CODENAME=noble\n"}, "x86_64", nil,
			nil, "keyring not found"},
		{"debian", map[string]string{"etc/os-release": "ID=debian\nVERSION_CODENAME=trixie\n", debianKey[1:]: "k"}, "aarch64", nil,
			[]string{"Suites: trixie trixie-updates trixie-backports", "URIs: https://mirror.example.com/debian-security/",
				"Suites: trixie-security", "Components: main contrib non-free non-free-firmware"}, ""},
		{"mint keeps updates/security/backports", map[string]string{
			"etc/os-release": "ID=linuxmint\nVERSION_CODENAME=wilma\nUBUNTU_CODENAME=noble\n", mintKey[1:]: "k", ubuntuKey[1:]: "k"}, "x86_64", nil,
			[]string{"would write /etc/apt/sources.list.d/official-package-repositories.sources",
				"URIs: https://mirror.example.com/linuxmint/", "Suites: wilma", "Components: main upstream import backport",
				"Suites: noble noble-updates noble-backports noble-security"}, ""},
		{"lmde", map[string]string{
			"etc/os-release": "ID=linuxmint\nVERSION_CODENAME=faye\nDEBIAN_CODENAME=bookworm\n", mintKey[1:]: "k", debianKey[1:]: "k"}, "x86_64", nil,
			[]string{"Suites: bookworm bookworm-updates bookworm-backports", "Suites: bookworm-security"}, ""},
		{"almalinux", map[string]string{"etc/os-release": "ID=\"almalinux\"\nVERSION_ID=\"9.5\"\n",
			"etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-9": "k"}, "x86_64", nil,
			[]string{"would write /etc/yum.repos.d/mirrord-almalinux.repo", "baseurl=https://mirror.example.com/almalinux/9/BaseOS/$basearch/os/",
				"gpgcheck=1", "gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-9", "[mirrord-almalinux-appstream]"}, ""},
		{"epel by --repo", map[string]string{"etc/os-release": "ID=almalinux\nVERSION_ID=9.5\n",
			"etc/pki/rpm-gpg/RPM-GPG-KEY-EPEL-9": "k"}, "x86_64", []string{"--repo", "epel"},
			[]string{"baseurl=https://mirror.example.com/epel/9/Everything/$basearch/"}, ""},
		{"arch", map[string]string{"etc/os-release": "ID=arch\n"}, "x86_64", []string{"--repo", "archlinux"},
			[]string{"Server = https://mirror.example.com/archlinux/$repo/os/$arch"}, ""},
		{"alpine", map[string]string{"etc/os-release": "ID=alpine\n", "etc/alpine-release": "3.22.1\n"}, "x86_64", nil,
			[]string{"https://mirror.example.com/alpine/v3.22/main", "https://mirror.example.com/alpine/v3.22/community"}, ""},
		{"unknown distro", map[string]string{"etc/os-release": "ID=plan9\n"}, "x86_64", nil, nil, "unsupported"},
		{"not mirrored", map[string]string{"etc/os-release": "ID=manjaro\n"}, "x86_64", nil, nil, "not mirrored"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := fakeRoot(t, c.files)
			before := snapshot(t, root)
			out, err := runSetup(t, script, root, c.arch, append([]string{"--dry-run"}, c.args...)...)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(out, c.wantErr) {
					t.Fatalf("want failure %q, got err=%v\n%s", c.wantErr, err, out)
				}
			} else if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q\n%s", w, out)
				}
			}
			if after := snapshot(t, root); after != before {
				t.Errorf("dry run changed the tree:\n%s\n---\n%s", before, after)
			}
		})
	}
}

func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		b.WriteString(rel + " " + fi.Mode().String())
		if fi.Mode().IsRegular() {
			c, _ := os.ReadFile(p)
			b.WriteString(" " + string(c))
		}
		b.WriteString("\n")
		return nil
	})
	return b.String()
}

func TestSetupApplyAndRestore(t *testing.T) {
	script := renderTestSetup(t)
	orig := "deb http://archive.ubuntu.com/ubuntu noble main\n# comment\n"
	root := fakeRoot(t, map[string]string{
		"etc/os-release":       "ID=ubuntu\nVERSION_CODENAME=noble\n",
		ubuntuKey[1:]:          "k",
		"etc/apt/sources.list": orig,
	})
	before := snapshot(t, root)
	for i := range 2 { // a second run must not overwrite the original backups
		out, err := runSetup(t, script, root, "x86_64")
		if err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, out)
		}
	}
	src := read(t, filepath.Join(root, "etc/apt/sources.list.d/ubuntu.sources"))
	if !strings.Contains(src, "Signed-By: "+ubuntuKey) || !strings.Contains(src, "noble-security") {
		t.Fatalf("ubuntu.sources = %q", src)
	}
	sl := read(t, filepath.Join(root, "etc/apt/sources.list"))
	if !strings.Contains(sl, "# deb http://archive.ubuntu.com/ubuntu noble main") {
		t.Fatalf("sources.list not disabled: %q", sl)
	}
	if b := read(t, filepath.Join(root, "var/backups/mirrord-setup/etc/apt/sources.list")); b != orig {
		t.Fatalf("backup = %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "var/backups/mirrord-setup/etc/apt/sources.list.d/ubuntu.sources.none")); err != nil {
		t.Fatalf("no 'did not exist' marker: %v", err)
	}
	// Dry-run restore changes nothing; restore brings the originals back.
	mid := snapshot(t, root)
	if out, err := runSetup(t, script, root, "x86_64", "--restore", "--dry-run"); err != nil || !strings.Contains(out, "would restore /etc/apt/sources.list") {
		t.Fatalf("restore dry run: %v\n%s", err, out)
	}
	if snapshot(t, root) != mid {
		t.Fatal("restore --dry-run changed files")
	}
	if out, err := runSetup(t, script, root, "x86_64", "--restore"); err != nil {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	if read(t, filepath.Join(root, "etc/apt/sources.list")) != orig {
		t.Fatal("sources.list not restored")
	}
	if _, err := os.Stat(filepath.Join(root, "etc/apt/sources.list.d/ubuntu.sources")); !os.IsNotExist(err) {
		t.Fatal("ubuntu.sources not removed")
	}
	// Only empty backup directories (and sources.list.d) remain.
	_ = filepath.Walk(filepath.Join(root, "var"), func(p string, fi os.FileInfo, _ error) error {
		if fi != nil && !fi.IsDir() {
			t.Errorf("leftover %s", p)
		}
		return nil
	})
	_ = before
}

func TestSetupPacmanKeepsOtherServers(t *testing.T) {
	script := renderTestSetup(t)
	root := fakeRoot(t, map[string]string{
		"etc/os-release":          "ID=arch\n",
		"etc/pacman.d/mirrorlist": "Server = https://other.example/$repo/os/$arch\n",
	})
	for range 2 {
		if out, err := runSetup(t, script, root, "x86_64", "--repo", "archlinux"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	got := read(t, filepath.Join(root, "etc/pacman.d/mirrorlist"))
	want := "Server = https://mirror.example.com/archlinux/$repo/os/$arch\nServer = https://other.example/$repo/os/$arch\n"
	if got != want {
		t.Fatalf("mirrorlist = %q, want %q", got, want)
	}
}

// Only the distribution's own archive lines of sources.list are disabled;
// third-party repositories in the same file keep working.
func TestSetupDisableKeepsForeignRepositories(t *testing.T) {
	script := renderTestSetup(t)
	orig := "deb http://ir.archive.ubuntu.com/ubuntu noble main restricted\n" +
		"deb-src http://archive.ubuntu.com/ubuntu noble main\n" +
		"deb [arch=amd64] http://security.ubuntu.com/ubuntu noble-security main\n" +
		"deb https://mirror.example.com/ubuntu/ noble main\n" +
		"deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable\n" +
		"deb https://ppa.launchpadcontent.net/foo/bar/ubuntu noble main\n" +
		"deb http://repo.corp.example/ubuntu-internal noble main\n" +
		"# deb http://archive.ubuntu.com/ubuntu noble-proposed main\n"
	root := fakeRoot(t, map[string]string{
		"etc/os-release":       "ID=ubuntu\nVERSION_CODENAME=noble\n",
		ubuntuKey[1:]:          "k",
		"etc/apt/sources.list": orig,
	})
	var out string
	for i := range 2 {
		o, err := runSetup(t, script, root, "x86_64")
		if err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, o)
		}
		out += o
	}
	sl := read(t, filepath.Join(root, "etc/apt/sources.list"))
	for _, l := range strings.Split(orig, "\n") {
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		foreign := strings.Contains(l, "docker") || strings.Contains(l, "launchpad") || strings.Contains(l, "corp.example")
		commented := strings.Contains(sl, "\n# "+l+"\n")
		kept := strings.Contains(sl, "\n"+l+"\n")
		if foreign && (!kept || commented) || !foreign && (!commented || kept) {
			t.Errorf("line %q: foreign=%v kept=%v commented=%v\n%s", l, foreign, kept, commented, sl)
		}
	}
	if strings.Count(sl, "Disabled by mirrord") != 1 {
		t.Errorf("header written %d times:\n%s", strings.Count(sl, "Disabled by mirrord"), sl)
	}
	if !strings.Contains(out, "kept in /etc/apt/sources.list") || !strings.Contains(out, "  deb http://repo.corp.example/ubuntu-internal noble main") {
		t.Errorf("kept lines not reported:\n%s", out)
	}
	if b := read(t, filepath.Join(root, "var/backups/mirrord-setup/etc/apt/sources.list")); b != orig {
		t.Fatalf("backup = %q", b)
	}
}

// Alpine: only the untagged main/community lines of the running branch are
// replaced; tagged, edge, local and private repositories stay.
func TestSetupAlpineKeepsOtherRepositories(t *testing.T) {
	script := renderTestSetup(t)
	orig := "https://dl-cdn.alpinelinux.org/alpine/v3.22/main\n" +
		"http://other.mirror.example/alpine/v3.22/community/\n" +
		"https://dl-cdn.alpinelinux.org/alpine/v3.22/main\n" +
		"@testing https://dl-cdn.alpinelinux.org/alpine/edge/testing\n" +
		"@edge https://dl-cdn.alpinelinux.org/alpine/edge/main\n" +
		"/home/build/packages/main\n" +
		"https://pkgs.corp.example/alpine/v3.22/internal\n" +
		"#https://dl-cdn.alpinelinux.org/alpine/v3.22/testing\n"
	root := fakeRoot(t, map[string]string{
		"etc/os-release":       "ID=alpine\n",
		"etc/alpine-release":   "3.22.1\n",
		"etc/apk/repositories": orig,
	})
	for i := range 2 {
		if out, err := runSetup(t, script, root, "x86_64"); err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, out)
		}
	}
	got := read(t, filepath.Join(root, "etc/apk/repositories"))
	want := "https://mirror.example.com/alpine/v3.22/main\n" +
		"https://mirror.example.com/alpine/v3.22/community\n" +
		"@testing https://dl-cdn.alpinelinux.org/alpine/edge/testing\n" +
		"@edge https://dl-cdn.alpinelinux.org/alpine/edge/main\n" +
		"/home/build/packages/main\n" +
		"https://pkgs.corp.example/alpine/v3.22/internal\n" +
		"#https://dl-cdn.alpinelinux.org/alpine/v3.22/testing\n"
	if got != want {
		t.Fatalf("repositories =\n%s\nwant\n%s", got, want)
	}
	// No file at all: main and community are written.
	root2 := fakeRoot(t, map[string]string{"etc/os-release": "ID=alpine\n", "etc/alpine-release": "3.22.1\n"})
	if out, err := runSetup(t, script, root2, "x86_64"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := read(t, filepath.Join(root2, "etc/apk/repositories")); got != "https://mirror.example.com/alpine/v3.22/main\nhttps://mirror.example.com/alpine/v3.22/community\n" {
		t.Fatalf("fresh repositories = %q", got)
	}
}

// The architecture check uses the package manager's architecture, not the
// kernel's (64-bit kernel with a 32-bit userland and the reverse).
func TestSetupArchFromPackageManager(t *testing.T) {
	script := renderTestSetup(t)
	cases := []struct {
		name, dpkg, uname string
		ok                bool
	}{
		{"armhf userland on aarch64 kernel is refused", "armhf", "aarch64", false},
		{"arm64 userland on armv7l kernel is accepted", "arm64", "armv7l", true},
		{"no dpkg: kernel arch", "", "x86_64", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin := t.TempDir()
			fake := func(name, out string) {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho "+out+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if c.dpkg != "" {
				fake("dpkg", c.dpkg)
			}
			fake("uname", c.uname)
			root := fakeRoot(t, map[string]string{"etc/os-release": "ID=debian\nVERSION_CODENAME=trixie\n", debianKey[1:]: "k"})
			cmd := exec.Command("/bin/sh", script, "--dry-run")
			path := bin + ":/usr/bin:/bin"
			if c.dpkg == "" {
				// hide a real dpkg of the host
				path = bin + ":" + hideDpkg(t)
			}
			cmd.Env = []string{"PATH=" + path, "ROOT=" + root, "TMPDIR=" + t.TempDir()}
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Fatalf("err %v, want ok=%v\n%s", err, c.ok, out)
			}
			if !c.ok && !strings.Contains(string(out), "debian for armhf is not mirrored") {
				t.Fatalf("output %s", out)
			}
		})
	}
}

// hideDpkg returns a directory with links to the tools setup.sh needs, but
// no dpkg.
func hideDpkg(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"sed", "head", "tr", "cat", "grep", "awk", "mktemp", "rm", "mkdir", "cp", "chmod", "mv", "id", "dirname", "cut", "find", "sort"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
