package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// setup-production.sh runs on the production host as root; here only the
// parts that need no root are exercised: syntax, help, and the YAML edits
// it makes to mirrord.yaml / mirrors.yaml (on copies of the examples).

func TestSetupScriptSyntaxAndHelp(t *testing.T) {
	bash := needBash(t)
	if out, err := exec.Command(bash, "-n", "setup-production.sh").CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
	out, err := exec.Command(bash, "setup-production.sh", "help").CombinedOutput()
	if err != nil {
		t.Fatalf("help: %v\n%s", err, out)
	}
	for _, c := range []string{"preflight", "backup", "install", "configure", "plan", "shadow", "panel", "report", "status", "all", "--allow"} {
		if !strings.Contains(string(out), c) {
			t.Errorf("help does not mention %s", c)
		}
	}
	if out, err := exec.Command(bash, "setup-production.sh", "bogus").CombinedOutput(); err == nil {
		t.Errorf("unknown command accepted:\n%s", out)
	}
}

func sourceSetup(t *testing.T, bash, script string) string {
	t.Helper()
	cmd := exec.Command(bash, "-c", "set -euo pipefail; source ./setup-production.sh; "+script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

func TestSetupFillsVolumeUUIDs(t *testing.T) {
	bash := needBash(t)
	f := filepath.Join(t.TempDir(), "mirrord.yaml")
	src, err := os.ReadFile("examples/mirrord.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, src, 0o644); err != nil {
		t.Fatal(err)
	}
	sourceSetup(t, bash, "yaml_set_volume_uuid "+f+" /mnt2 1111-aaaa; yaml_set_volume_uuid "+f+" /mnt 2222-bbbb; yaml_set_volume_uuid "+f+" /mnt 9999-cccc")
	got, _ := os.ReadFile(f)
	s := string(got)
	if !strings.Contains(s, "mount: /mnt2\n    uuid: \"1111-aaaa\"") || !strings.Contains(s, "mount: /mnt\n    uuid: \"2222-bbbb\"") {
		t.Errorf("uuids not filled:\n%s", s)
	}
	if strings.Contains(s, "9999-cccc") {
		t.Error("an already set uuid was overwritten")
	}
	if !strings.Contains(s, "mount: /mnt3\n    uuid: \"\"") {
		t.Error("an unrelated volume was changed")
	}
	if strings.Count(s, "\n") != strings.Count(string(src), "\n") {
		t.Error("line count changed")
	}
	mounts := sourceSetup(t, bash, "CONF=/nonexistent; volume_mounts")
	if strings.Fields(mounts)[0] != "/mnt" || len(strings.Fields(mounts)) != 3 {
		t.Errorf("volume_mounts = %q", mounts)
	}
}

func TestSetupAddsDebianTrace(t *testing.T) {
	bash := needBash(t)
	f := filepath.Join(t.TempDir(), "mirrors.yaml")
	in := "mirrors:\n  - id: debian\n    path: /mnt2/debian\n    profile: legacy-rhel\n    health:\n      kind: apt\n      sentinel: project/trace/master\n  - id: debian-security\n    health:\n      kind: apt\n"
	if err := os.WriteFile(f, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	sourceSetup(t, bash, "yaml_add_trace "+f+" debian mirror.hostbaran.com")
	got, _ := os.ReadFile(f)
	want := strings.Replace(in, "    profile: legacy-rhel\n", "    profile: legacy-rhel\n    trace:\n      file: project/trace/mirror.hostbaran.com\n      hostname: mirror.hostbaran.com\n", 1)
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// second run: already there, file unchanged, exit 2
	out := sourceSetup(t, bash, "rc=0; yaml_add_trace "+f+" debian mirror.hostbaran.com || rc=$?; echo rc=$rc")
	if !strings.Contains(out, "rc=2") {
		t.Errorf("rerun: %s", out)
	}
	out = sourceSetup(t, bash, "rc=0; yaml_add_trace "+f+" nope mirror.hostbaran.com || rc=$?; echo rc=$rc")
	if !strings.Contains(out, "rc=1") {
		t.Errorf("missing mirror: %s", out)
	}
	if again, _ := os.ReadFile(f); string(again) != want {
		t.Error("file changed by a failed run")
	}
}
