package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

func TestCheckConfigExamples(t *testing.T) {
	var out, errb bytes.Buffer
	if code := runCheckConfig([]string{"-dir", "../../deploy/examples"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d\nstderr: %s", code, errb.String())
	}
	s := out.String()
	if n := strings.Count(s, "/usr/bin/rsync "); n != 20 {
		t.Errorf("%d rsync argv lines, want 20", n)
	}
	for _, want := range []string{
		"/root/archive.sh\n",
		"/usr/bin/rsync --exclude=/project/trace/mirror.hostbaran.com -rlptvH --numeric-ids --partial --delete-after --delay-updates --safe-links --chmod=ug-s --timeout=600 --stats rsync://ftp.tr.debian.org/debian/ /mnt2/debian/\n",
		"OK: 22 mirrors, 1 instant mirrors, 3 volumes",
		"# site ../../deploy/examples/site.yaml: 27 entries\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
}

func TestCheckConfigInvalid(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "mirrord.yaml"), []byte("volumes: [{id: mnt, mount: /mnt}]\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "mirrors.yaml"), []byte(`mirrors:
  - {id: a, name: A, category: debian, volume: mnt, path: /mnt/a, upstreams: ["ftp://x"], schedule: "* * *", profile: rsync-archive, health: {kind: apt}}
`), 0o644)
	var out, errb bytes.Buffer
	if code := runCheckConfig([]string{"-dir", dir}, &out, &errb); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	for _, want := range []string{"INVALID", "mirrors.yaml: mirrors[0].upstreams[0]", "mirrors.yaml: mirrors[0].schedule"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb.String())
		}
	}
	if code := runCheckConfig([]string{"extra"}, &out, &errb); code != 2 {
		t.Errorf("usage error exit %d", code)
	}
}

func TestCheckConfigSiteData(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"mirrord.yaml", "mirrors.yaml", "ondemand.yaml"} {
		b, err := os.ReadFile(filepath.Join("../../deploy/examples", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name     string
		site     string // "" = no site.yaml
		code     int
		inStderr string
	}{
		{"missing is a warning", "", 0, "does not exist"},
		{"unknown key", "bogus: 1\n", 1, "site data"},
		{"empty", "\n", 1, "empty file"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, "site.yaml")
			os.Remove(p)
			if tc.site != "" {
				if err := os.WriteFile(p, []byte(tc.site), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var out, errb bytes.Buffer
			if code := runCheckConfig([]string{"-dir", dir}, &out, &errb); code != tc.code {
				t.Fatalf("exit %d, want %d\nstderr: %s", code, tc.code, errb.String())
			}
			if !strings.Contains(errb.String(), tc.inStderr) {
				t.Errorf("stderr lacks %q:\n%s", tc.inStderr, errb.String())
			}
		})
	}
}

func makeOldDB(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite3", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE mirrors (id INTEGER PRIMARY KEY, name TEXT, display_name TEXT, distribution TEXT, repo_type TEXT, status TEXT, webroot_symlink TEXT, created_at TEXT, updated_at TEXT)`,
		`CREATE TABLE storage_locations (id INTEGER PRIMARY KEY, path TEXT, fs_uuid TEXT, min_free_bytes INTEGER)`,
		`CREATE TABLE sync_tasks (id INTEGER PRIMARY KEY, mirror_id INTEGER, name TEXT, adapter_type TEXT, enabled INTEGER, source TEXT, destination TEXT, flags_json TEXT, excludes_json TEXT, lock_resource TEXT, legacy_lock_path TEXT, trace_file_rel TEXT, timeout_sec INTEGER, priority INTEGER)`,
		`CREATE TABLE schedules (id INTEGER PRIMARY KEY, task_id INTEGER, kind TEXT, cron_expr TEXT, tz TEXT, enabled INTEGER)`,
		`CREATE TABLE ondemand_mirrors (id INTEGER PRIMARY KEY, name TEXT, domain TEXT, filename TEXT, origin_base TEXT, origin_host TEXT, storage_root TEXT, enabled INTEGER, max_concurrent INTEGER, max_file_mb INTEGER, ttl_sec INTEGER, stale_grace_sec INTEGER, parallel_min_mb INTEGER, fetch_connections INTEGER, ssl_mode TEXT)`,
		`INSERT INTO storage_locations VALUES (1,'/mnt',NULL,53687091200),(2,'/mnt2','1f0e2d3c-4b5a-6978-8a9b-0c1d2e3f4a5b',53687091200)`,
		`INSERT INTO mirrors VALUES (1,'debian','Debian','Debian','apt','active','/mnt/mirror.hostbaran.com/debian','t','t')`,
		`INSERT INTO sync_tasks VALUES (1,1,'debian','rsync',1,'rsync://ftp.tr.debian.org/debian/','/mnt2/debian','["-avH","--numeric-ids","--partial","--delete-after","--delay-updates","--timeout=600"]','[]','path:/mnt2/debian',NULL,'project/trace/mirror.hostbaran.com',28800,8)`,
		`INSERT INTO schedules VALUES (1,1,'cron','7 */12 * * *','UTC',1)`,
		`INSERT INTO ondemand_mirrors VALUES (1,'repo.example.org','repo.mirror.example.com','repo.example.org.conf','https://repo.example.org','repo.example.org','/mnt/repo.example.org',1,4,4096,0,86400,0,8,'auto')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return p
}

func TestImportLegacy(t *testing.T) {
	dbPath := makeOldDB(t)
	out := filepath.Join(t.TempDir(), "conf")
	var stdout, stderr bytes.Buffer
	if code := runImportLegacy([]string{"--db", dbPath, "--out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "volumes:") || !strings.Contains(stdout.String(), "1 mirrors") {
		t.Errorf("stdout:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "warning: instant mirror repo-example-org: old name") {
		t.Errorf("stderr lacks warnings:\n%s", stderr.String())
	}
	// Assemble mirrord.yaml from the printed volumes block and check the whole dir.
	vol := stdout.String()[strings.Index(stdout.String(), "volumes:"):]
	if err := os.WriteFile(filepath.Join(out, config.GlobalFileName), []byte(vol), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(out)
	if err != nil {
		t.Fatalf("imported config does not load:\n%v", err)
	}
	if len(c.Mirrors) != 1 || c.Mirrors[0].Profile != "legacy-debian" || c.OnDemand[0].ParallelMinMB != 0 || c.OnDemand[0].TLS.Mode != "acme" {
		t.Errorf("loaded %+v %+v", c.Mirrors, c.OnDemand)
	}
	if c.Global.Volumes[1].UUID != "1f0e2d3c-4b5a-6978-8a9b-0c1d2e3f4a5b" {
		t.Errorf("volumes %+v", c.Global.Volumes)
	}

	// No overwrite without -force.
	before, _ := os.ReadFile(filepath.Join(out, config.MirrorsFileName))
	stderr.Reset()
	if code := runImportLegacy([]string{"-db", dbPath, "-out", out}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "exists") {
		t.Fatalf("second run exit %d: %s", code, stderr.String())
	}
	after, _ := os.ReadFile(filepath.Join(out, config.MirrorsFileName))
	if !bytes.Equal(before, after) {
		t.Error("file overwritten without -force")
	}
	if code := runImportLegacy([]string{"-db", dbPath, "-out", out, "-force"}, &stdout, &stderr); code != 0 {
		t.Fatalf("-force exit %d: %s", code, stderr.String())
	}
	if code := runImportLegacy([]string{"-db", dbPath}, &stdout, &stderr); code != 2 {
		t.Errorf("missing -out: exit %d", code)
	}
	if code := runImportLegacy([]string{"-db", filepath.Join(out, "nope.db"), "-out", t.TempDir()}, &stdout, &stderr); code != 1 {
		t.Errorf("missing db: exit %d", code)
	}
}
