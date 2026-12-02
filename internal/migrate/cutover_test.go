package migrate

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/volume"
)

const testUUID = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"

type cutoverEnv struct {
	t    *testing.T
	root string
	ins  *volume.Inspector
}

func (e *cutoverEnv) p(s string) string { return filepath.Join(e.root, s) }

func (e *cutoverEnv) write(rel, content string, mode os.FileMode) {
	e.t.Helper()
	must(e.t, os.MkdirAll(filepath.Dir(e.p(rel)), 0o755))
	must(e.t, os.WriteFile(e.p(rel), []byte(content), mode))
	must(e.t, os.Chmod(e.p(rel), mode))
}

// newCutoverEnv builds a fake host: volume v1 mounted at <root>/vol with
// testUUID, volume v2 (<root>/vol2) not mounted, an instant-mirror root,
// legacy lock, DB file, secrets and a crontab.
func newCutoverEnv(t *testing.T, shadow bool) *cutoverEnv {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	e := &cutoverEnv{t: t, root: tmp}
	for _, d := range []string{"vol/m1", "vol/m2", "vol2/m3", "vol/od/a/b", "dev/disk/by-uuid", "etc", "state", "run"} {
		must(t, os.MkdirAll(e.p(d), 0o755))
	}
	must(t, os.WriteFile(e.p("dev/sdz1"), nil, 0o600))
	must(t, os.Symlink("../../sdz1", e.p("dev/disk/by-uuid/"+testUUID)))
	e.write("mountinfo", fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %[1]s/vol rw,nosuid,nodev,relatime - ext4 %[1]s/dev/sdz1 rw\n", tmp), 0o644)
	e.ins = &volume.Inspector{
		MountInfoPath: e.p("mountinfo"),
		ByUUIDDir:     e.p("dev/disk/by-uuid"),
		Statfs:        func(string) (volume.Space, error) { return volume.Space{Total: 1 << 40, Free: 1 << 39}, nil },
	}
	e.write("etc/mirrord.yaml", fmt.Sprintf(`state_dir: %[1]s/state
run_dir: %[1]s/run
shadow: %[2]t
volumes:
  - id: v1
    mount: %[1]s/vol
    uuid: %[3]s
    min_free: 1G
  - id: v2
    mount: %[1]s/vol2
    min_free: 0
notify:
  telegram:
    token_file: %[1]s/etc/telegram.token
    chat_ids: [1]
`, tmp, shadow, testUUID), 0o644)
	mirror := func(id, vol, lock string) string {
		s := fmt.Sprintf(`  - id: %[1]s
    name: %[1]s
    category: app
    volume: %[2]s
    path: %[3]s/%[2]s/%[1]s
    enabled: true
    upstreams: ["rsync://up.example.org/%[1]s/"]
    schedule: "0 0 * * *"
    profile: rsync-archive
    health: {kind: generic, sentinel: TIME}
`, id, strings.Replace(vol, "v1", "vol", 1), tmp)
		s = strings.Replace(s, "volume: vol\n", "volume: v1\n", 1)
		s = strings.Replace(s, "volume: vol2\n", "volume: v2\n", 1)
		if lock != "" {
			s += "    legacy_lock: " + lock + "\n"
		}
		return s
	}
	e.write("etc/mirrors.yaml", "mirrors:\n"+mirror("m1", "v1", e.p("run/m1.lock"))+mirror("m2", "v1", e.p("run/m2.lock"))+mirror("m3", "vol2", ""), 0o644)
	e.write("etc/ondemand.yaml", fmt.Sprintf(`mirrors:
  - id: od1
    domain: od.example.org
    enabled: true
    origin: https://origin.example.org
    root: %s/vol/od
    stale_grace: 24h
    parallel_min_mb: 2
`, tmp), 0o644)
	e.write("etc/fetcher-admin.secret", "0123456789abcdef0123\n", 0o600)
	e.write("etc/telegram.token", "4242:AAAA\n", 0o644) // too open
	e.write("run/m1.lock", "", 0o640)
	e.write("state/mirrord.db", "", 0o640)
	e.write("crontab", fmt.Sprintf(`0 0 * * * /usr/bin/rsync -a rsync://up.example.org/m1/ %[1]s/vol/m1/
0 1 * * * /usr/bin/flock -n %[1]s/run/m2.lock -c "/usr/bin/rsync -a rsync://up.example.org/m2/ %[1]s/vol/m2/"
0 2 * * * /usr/bin/rsync -a rsync://x.example.org/x/ /mnt/nowhere/
# 0 3 * * * /usr/bin/rsync -a rsync://up.example.org/m3/ %[1]s/vol2/m3/
`, tmp), 0o600)
	return e
}

func (e *cutoverEnv) run(mut ...func(*CutoverOptions)) []Check {
	me := Account{UID: os.Getuid(), GID: os.Getgid(), Groups: []int{os.Getgid()}}
	o := CutoverOptions{ConfigDir: e.p("etc"), Inspector: e.ins, Crontabs: []string{e.p("crontab")},
		LookupUser: func(string) (Account, error) { return me, nil }}
	for _, f := range mut {
		f(&o)
	}
	return Cutover(o)
}

func statusOf(cs []Check, name, subject string) string {
	for _, c := range cs {
		if c.Name == name && c.Subject == subject {
			return c.Status
		}
	}
	return "missing"
}

func findCheck(cs []Check, name, subject string) Check {
	for _, c := range cs {
		if c.Name == name && c.Subject == subject {
			return c
		}
	}
	return Check{Status: "missing"}
}

func TestCutoverCheck(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("ownership checks are meaningless as root")
	}
	e := newCutoverEnv(t, false)
	must(t, os.Chmod(e.p("vol/od/a/b"), 0o555)) // a cache dir the fetch user cannot write
	t.Cleanup(func() { _ = os.Chmod(e.p("vol/od/a/b"), 0o755) })
	cs := e.run()
	var b bytes.Buffer
	WriteChecks(&b, cs)
	out := b.String()
	want := []struct{ name, subject, status string }{
		{"config", e.p("etc"), Pass},
		{"mode", "shadow", Info},
		{"volume", "v1", Pass},
		{"volume", "v2", Fail},
		{"legacy-lock", "m1", Pass},
		{"legacy-lock", "m2", Warn},
		{"ondemand-owner", "od1", Fail},
		{"secret", "fetcher-admin", Pass},
		{"db-group", "mirrord.db", Pass},
		{"secret", "telegram", Fail},
		{"cron", "crontab:1", Fail}, // m1 runs live, the line has no flock
		{"cron", "crontab:2", Warn}, // shared flock
		{"cron", "crontab:3", Warn}, // unknown target
		{"cron", e.p("crontab"), Info},
	}
	for _, w := range want {
		if got := statusOf(cs, w.name, w.subject); got != w.status {
			t.Errorf("%s %s = %s, want %s\n%s", w.name, w.subject, got, w.status, out)
		}
	}
	if !Failed(cs) || !strings.Contains(out, "cut-over check: FAIL") || !strings.Contains(out, "3 active and 1 commented-out") {
		t.Errorf("output:\n%s", out)
	}
	if !strings.Contains(out, "vol/od/a/b") {
		t.Errorf("unwritable dir not named:\n%s", out)
	}
}

func TestCutoverCheckPassesWhenReady(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("ownership checks are meaningless as root")
	}
	e := newCutoverEnv(t, true)
	// Fix every failure of TestCutoverCheck: secrets, volumes, cron.
	must(t, os.Chmod(e.p("etc/telegram.token"), 0o600))
	e.write("mountinfo", fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %[1]s/vol rw,nosuid,nodev,relatime - ext4 %[1]s/dev/sdz1 rw\n61 1 8:18 / %[1]s/vol2 rw,relatime - ext4 %[1]s/dev/sdz2 rw\n", e.root), 0o644)
	cs := e.run(func(o *CutoverOptions) { o.Crontabs = []string{} })
	var b bytes.Buffer
	WriteChecks(&b, cs)
	if Failed(cs) {
		t.Fatalf("failed:\n%s", b.String())
	}
	if statusOf(cs, "volume", "v2") != Warn { // mounted, no uuid configured
		t.Errorf("v2:\n%s", b.String())
	}

	// A volume mounted without nosuid/nodev: WARN naming the options.
	e.write("mountinfo", fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %[1]s/vol rw,nodev,relatime - ext4 %[1]s/dev/sdz1 rw\n", e.root), 0o644)
	cs = e.run(func(o *CutoverOptions) { o.Crontabs = []string{} })
	if c := findCheck(cs, "volume", "v1"); c.Status != Warn || !strings.Contains(c.Detail, "without nosuid") {
		t.Errorf("v1 without nosuid: %+v", c)
	}
	e.write("mountinfo", fmt.Sprintf("1 0 253:0 / / rw - xfs /dev/root rw\n60 1 8:17 / %[1]s/vol rw,nosuid,nodev,relatime - ext4 %[1]s/dev/sdz1 rw\n61 1 8:18 / %[1]s/vol2 rw,relatime - ext4 %[1]s/dev/sdz2 rw\n", e.root), 0o644)

	// DB in another group / world readable: FAIL.
	other := os.Getgid() + 1
	cs = e.run(func(o *CutoverOptions) {
		o.Crontabs = []string{}
		o.LookupUser = func(name string) (Account, error) {
			return Account{UID: os.Getuid(), GID: other, Groups: []int{os.Getgid()}}, nil
		}
	})
	if statusOf(cs, "db-group", "mirrord.db") != Fail {
		t.Error("db in the wrong group passed")
	}
	// The fetcher secret owned by someone else than the fetch user.
	if statusOf(cs, "secret", "fetcher-admin") != Pass {
		t.Error("fetcher secret owner check uses the wrong uid")
	}
	cs = e.run(func(o *CutoverOptions) {
		o.Crontabs = []string{}
		o.LookupUser = func(name string) (Account, error) {
			return Account{UID: os.Getuid() + 1, GID: os.Getgid(), Groups: []int{os.Getgid()}}, nil
		}
	})
	if statusOf(cs, "secret", "fetcher-admin") != Fail || statusOf(cs, "ondemand-owner", "od1") != Fail {
		t.Error("files owned by another uid passed")
	}
}

func TestCutoverInvalidConfig(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "mirrord.yaml"), []byte("volumes: []\nbogus: 1\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "mirrors.yaml"), []byte("mirrors: []\n"), 0o644))
	cs := Cutover(CutoverOptions{ConfigDir: dir})
	if len(cs) != 1 || cs[0].Status != Fail || cs[0].Name != "config" {
		t.Errorf("checks = %+v", cs)
	}
}

func TestCheckScript(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		must(t, os.WriteFile(p, []byte(content), mode))
		must(t, os.Chmod(p, mode))
		return p
	}
	for _, tc := range []struct {
		path string
		want string
	}{
		{write("ok.sh", "#!/bin/sh\necho\n", 0o755), Pass},
		{write("noexec.sh", "#!/bin/sh\n", 0o644), Fail},
		{write("nobang.sh", "echo hi\n", 0o755), Fail},
		{filepath.Join(dir, "missing.sh"), Fail},
	} {
		if st, d := checkScript(tc.path); st != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.path, st, d, tc.want)
		}
	}
}

// TestCutoverCheckOldDB: with the crontab lines gone, a mirror mirrord runs
// live whose old DB task is still enabled FAILs (the old worker has no flock).
func TestCutoverCheckOldDB(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("ownership checks are meaningless as root")
	}
	e := newCutoverEnv(t, false)
	o := newOldDB(t)
	o.add(oldTask{name: "m1", source: "rsync://up.example.org/m1/", dest: e.p("vol/m1"), flags: `["-a"]`, sched: "0 0 * * *", enabled: true})
	o.add(oldTask{name: "m2", source: "rsync://up.example.org/m2/", dest: e.p("vol/m2"), flags: `["-a"]`, sched: "0 1 * * *", enabled: true, paused: true})
	o.add(oldTask{name: "m3", source: "rsync://up.example.org/m3/", dest: e.p("vol2/m3"), flags: `["-a"]`, sched: "0 3 * * *"})
	cs := e.run(func(c *CutoverOptions) { c.Crontabs = []string{}; c.OldDB = o.path })
	if st := statusOf(cs, "old-db", "m1"); st != Fail {
		t.Errorf("m1 (old task enabled, mirrord live) = %s", st)
	}
	for _, id := range []string{"m2", "m3"} { // paused / disabled in the old DB
		if st := statusOf(cs, "old-db", id); st != "missing" {
			t.Errorf("%s = %s", id, st)
		}
	}
	// Shadow mode: the old manager is meant to run it.
	e2 := newCutoverEnv(t, true)
	cs = e2.run(func(c *CutoverOptions) { c.Crontabs = []string{}; c.OldDB = o.path })
	if st := statusOf(cs, "old-db", "m1"); st != "missing" {
		t.Errorf("shadow: m1 = %s", st)
	}
	// Without -old-db nothing is checked; an unreadable DB fails.
	if st := statusOf(e.run(), "old-db", "m1"); st != "missing" {
		t.Errorf("no old db: m1 = %s", st)
	}
	cs = e.run(func(c *CutoverOptions) { c.OldDB = e.p("nope.db") })
	if st := statusOf(cs, "old-db", e.p("nope.db")); st != Fail {
		t.Errorf("missing old db = %s", st)
	}
}
