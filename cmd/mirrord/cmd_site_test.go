package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

func siteConfigDir(t *testing.T) (dir, root string) {
	t.Helper()
	root = t.TempDir()
	dir = filepath.Join(root, "etc")
	for _, d := range []string{"etc", "vol/ubuntu", "www", "state", "run"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	data, err := filepath.Abs("../../deploy/examples/site.yaml")
	if err != nil {
		t.Fatal(err)
	}
	g := `state_dir: ` + root + `/state
run_dir: ` + root + `/run
webroot: ` + root + `/www
site_url: https://mirror.example.com
rsync_url: rsync://mirror.example.com/
site: {data_file: ` + data + `}
volumes: [{id: v, mount: ` + root + `/vol, min_free: 0}]
`
	m := `mirrors:
  - {id: ubuntu, name: Ubuntu, category: debian, volume: v, path: ` + root + `/vol/ubuntu, enabled: true,
     upstreams: ["rsync://archive.ubuntu.com/ubuntu/"], schedule: "0 * * * *", profile: rsync-archive,
     health: {kind: apt}, publish: {https: true, rsync_module: true}}
`
	if err := os.WriteFile(filepath.Join(dir, "mirrord.yaml"), []byte(g), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mirrors.yaml"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, root
}

func TestSiteBuildCommand(t *testing.T) {
	dir, root := siteConfigDir(t)
	var out, errb bytes.Buffer
	if code := runSite([]string{"build", "-config-dir", dir}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "no database") || !strings.Contains(out.String(), "site built in "+root+"/www") {
		t.Fatalf("stdout %q stderr %q", out.String(), errb.String())
	}
	idx, err := os.ReadFile(filepath.Join(root, "www/index.html"))
	if err != nil || !strings.Contains(string(idx), `href="/about/ubuntu/"`) {
		t.Fatalf("index.html: %v", err)
	}

	// With a database: the health comes from it.
	st, err := store.Open(filepath.Join(root, "state", "mirrord.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.EnsureMirrorState(ctx, "ubuntu"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateHealth(ctx, "ubuntu", store.HealthLagging, "", 1); err != nil {
		t.Fatal(err)
	}
	st.Close()
	out.Reset()
	errb.Reset()
	if code := runSite([]string{"build", "-config-dir", dir}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if b, _ := os.ReadFile(filepath.Join(root, "www/mirrors.json")); !strings.Contains(string(b), `"health":"lagging"`) {
		t.Fatalf("mirrors.json: %s", b)
	}
	// Webroot override.
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if code := runSite([]string{"build", "-config-dir", dir, "-webroot", other}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(other, "setup.sh")); err != nil {
		t.Fatal(err)
	}
}

func TestSiteBuildCommandErrors(t *testing.T) {
	var out, errb bytes.Buffer
	for _, args := range [][]string{nil, {"serve"}, {"build", "extra"}} {
		if code := runSite(args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	dir, _ := siteConfigDir(t)
	if code := runSite([]string{"build", "-config-dir", dir, "-data", "/nonexistent/site.yaml"}, &out, &errb); code != 1 {
		t.Errorf("missing data: exit %d", code)
	}
	if code := runSite([]string{"build", "-config-dir", t.TempDir()}, &out, &errb); code != 1 {
		t.Errorf("missing config: exit %d", code)
	}
}

// TestSiteBuildShadow: in shadow mode the old system owns the webroot, so the
// command refuses it unless -webroot points elsewhere or -force is given.
func TestSiteBuildShadow(t *testing.T) {
	dir, root := siteConfigDir(t)
	g, err := os.ReadFile(filepath.Join(dir, "mirrord.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mirrord.yaml"), append(g, "shadow: true\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	for _, args := range [][]string{{"build", "-config-dir", dir}, {"build", "-config-dir", dir, "-webroot", root + "/www/"}} {
		if code := runSite(args, &out, &errb); code != 1 || !strings.Contains(errb.String(), "shadow mode") {
			t.Fatalf("%q: exit %d: %s", args, code, errb.String())
		}
	}
	if _, err := os.Stat(filepath.Join(root, "www/index.html")); !os.IsNotExist(err) {
		t.Fatalf("webroot written in shadow mode: %v", err)
	}
	other := filepath.Join(root, "preview")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if code := runSite([]string{"build", "-config-dir", dir, "-webroot", other}, &out, &errb); code != 0 {
		t.Fatalf("preview: exit %d: %s", code, errb.String())
	}
	if code := runSite([]string{"build", "-config-dir", dir, "-force"}, &out, &errb); code != 0 {
		t.Fatalf("-force: exit %d: %s", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "www/index.html")); err != nil {
		t.Fatal(err)
	}
}
