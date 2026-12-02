package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const exampleDir = "../../deploy/examples"

const minimalGlobal = `
volumes:
  - id: mnt2
    mount: /mnt2
`

const minimalMirror = `
mirrors:
  - id: debian
    name: Debian
    category: debian
    volume: mnt2
    path: /mnt2/debian
    enabled: true
    upstreams: ["rsync://ftp.tr.debian.org/debian/"]
    schedule: "7 */12 * * *"
    profile: rsync-archive
    health: {kind: apt}
`

func TestLoadExamples(t *testing.T) {
	c, err := Load(exampleDir)
	if err != nil {
		t.Fatalf("deploy/examples must pass validation:\n%v", err)
	}
	if len(c.Mirrors) != 22 {
		t.Errorf("examples have %d mirrors, want the 22 old tasks", len(c.Mirrors))
	}
	if len(c.Global.Volumes) != 3 || len(c.OnDemand) != 1 {
		t.Errorf("volumes=%d ondemand=%d", len(c.Global.Volumes), len(c.OnDemand))
	}
	for _, m := range c.Mirrors {
		if m.Profile != "script" && len(m.Upstreams) == 0 {
			t.Errorf("%s has no upstream", m.ID)
		}
	}
}

func TestLoadMissingFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load(empty dir) = %v, want not-exist error", err)
	}
	write(t, dir, GlobalFileName, minimalGlobal)
	write(t, dir, MirrorsFileName, minimalMirror)
	c, err := Load(dir) // ondemand.yaml is optional
	if err != nil {
		t.Fatal(err)
	}
	if c.Dir != dir || len(c.OnDemand) != 0 {
		t.Errorf("unexpected %+v", c)
	}
}

func write(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Parse("/etc/mirrord", []byte(minimalGlobal), []byte(minimalMirror), []byte(`
mirrors:
  - id: od1
    domain: od.example.com
    enabled: true
    origin: https://origin.example.com/base
    root: /mnt2/od1
`))
	if err != nil {
		t.Fatal(err)
	}
	g := c.Global
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"state_dir", g.StateDir, "/var/lib/mirrord"},
		{"run_dir", g.RunDir, "/run/mirrord"},
		{"webroot", g.Webroot, "/mnt/mirror.hostbaran.com"},
		{"rsync_bin", g.RsyncBin, "/usr/bin/rsync"},
		{"nginx_bin", g.NginxBin, "/usr/sbin/nginx"},
		{"timezone", g.Timezone, "Asia/Tehran"},
		{"panel_user", g.PanelUser, "mirrord-panel"},
		{"fetch_user", g.FetchUser, "mirrord-fetch"},
		{"max_global", g.Limits.MaxGlobal, 2},
		{"max_per_volume", g.Limits.MaxPerVolume, 1},
		{"max_per_upstream", g.Limits.MaxPerUpstream, 1},
		{"misfire_window", g.Limits.MisfireWindow.Duration, 30 * time.Minute},
		{"max_attempts", g.Limits.MaxAttempts, 2},
		{"retry_backoff", len(g.Limits.RetryBackoff), 2},
		{"retry_backoff[1]", g.Limits.RetryBackoff[1].Duration, time.Hour},
		{"stop_grace", g.Limits.StopGrace.Duration, 30 * time.Second},
		{"run_logs", g.Retention.RunLogs.Duration, 90 * day},
		{"runs", g.Retention.Runs.Duration, 2 * year},
		{"health_checks", g.Retention.HealthChecks.Duration, 90 * day},
		{"samples", g.Retention.Samples.Duration, 30 * day},
		{"backups", g.Retention.Backups, 14},
		{"health.interval", g.Health.Interval.Duration, time.Hour},
		{"dedup_window", g.Notify.DedupWindow.Duration, 6 * time.Hour},
		{"site.data_file", g.Site.DataFile, "/etc/mirrord/site.yaml"},
		{"rsyncd.file", g.Rsyncd.File, "/etc/rsyncd.d/mirrord.conf"},
		{"rsyncd.pid_file", g.Rsyncd.PidFile, "/var/run/rsyncd.pid"},
		{"nginx.conf_dir", g.Nginx.ConfDir, "/etc/nginx/mirrord"},
		{"nginx.log_dir", g.Nginx.LogDir, "/var/log/nginx/mirrord"},
		{"nginx.fetcher_addr", g.Nginx.FetcherAddr, "unix:/run/mirrord-fetcher/fetch.sock"},
		{"nginx.proxy_read_timeout", g.Nginx.ProxyReadTimeout.Duration, 3600 * time.Second},
		{"volume.min_free", g.Volumes[0].MinFree, Size(50 << 30)},
		{"volume.warn_pct", g.Volumes[0].WarnPct, 85},
		{"volume.crit_pct", g.Volumes[0].CritPct, 92},
		{"mirror.timeout", c.Mirrors[0].Timeout.Duration, 8 * time.Hour},
		{"mirror.io_timeout", c.Mirrors[0].IOTimeout.Duration, 600 * time.Second},
		{"mirror.priority", c.Mirrors[0].Priority, 9},
		{"mirror.web_name", c.Mirrors[0].WebName, "debian"},
		{"mirror.delete", c.Mirrors[0].Delete, DeleteDelay},
		{"mirror.max_age", c.Mirrors[0].Health.MaxAge.Duration, 24 * time.Hour}, // 2 × 12h
		{"od.stale_grace", c.OnDemand[0].StaleGrace.Duration, 24 * time.Hour},
		{"od.max_concurrent", c.OnDemand[0].MaxConcurrent, 4},
		{"od.max_file_mb", c.OnDemand[0].MaxFileMB, 4096},
		{"od.max_cache_mb", c.OnDemand[0].MaxCacheMB, 0},
		{"od.fetch_connections", c.OnDemand[0].FetchConnections, 8},
		{"od.parallel_min_mb", c.OnDemand[0].ParallelMinMB, 2},
		{"od.ttl", c.OnDemand[0].TTL.Duration, time.Duration(0)},
		{"od.tls.mode", c.OnDemand[0].TLS.Mode, "acme"},
	}
	for _, ck := range checks {
		if ck.got != ck.want {
			t.Errorf("default %s = %v, want %v", ck.name, ck.got, ck.want)
		}
	}
}

func TestMaxAgeFloor(t *testing.T) {
	mir := strings.Replace(minimalMirror, `"7 */12 * * *"`, `"*/30 * * * *"`, 1)
	c, err := Parse("", []byte(minimalGlobal), []byte(mir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Mirrors[0].Health.MaxAge.Duration; got != 6*time.Hour {
		t.Errorf("max_age = %v, want the 6h floor", got)
	}
}

func TestExplicitZeroKept(t *testing.T) {
	glob := minimalGlobal + "    min_free: 0\n"
	c, err := Parse("", []byte(glob), []byte(minimalMirror), []byte(`
mirrors:
  - id: od1
    domain: od.example.com
    enabled: true
    origin: https://origin.example.com
    root: /mnt2/od1
    ttl: 1h
    stale_grace: 0s
    parallel_min_mb: 0
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Global.Volumes[0].MinFree != 0 {
		t.Errorf("explicit min_free 0 overridden: %v", c.Global.Volumes[0].MinFree)
	}
	if o := c.OnDemand[0]; o.StaleGrace.Duration != 0 || o.ParallelMinMB != 0 || o.TTL.Duration != time.Hour {
		t.Errorf("explicit zeros overridden: %+v", o)
	}
}

func TestStrictDecoding(t *testing.T) {
	tests := []struct {
		name, global, mirrors, want string
	}{
		{"unknown global key", minimalGlobal + "bogus: 1\n", minimalMirror, "field bogus not found"},
		{"unknown nested key", minimalGlobal + "limits:\n  max_globl: 3\n", minimalMirror, "field max_globl not found"},
		{"unknown mirror key", minimalGlobal, minimalMirror + "    rsync_flags: [-a]\n", "field rsync_flags not found"},
		{"two documents", minimalGlobal + "---\nshadow: true\n", minimalMirror, "only one YAML document"},
		{"bad duration", minimalGlobal + "health:\n  interval: 5\n", minimalMirror, "want e.g. 30m"},
		{"bad type", minimalGlobal, minimalMirror + "    priority: high\n", "cannot unmarshal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse("", []byte(tt.global), []byte(tt.mirrors), nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}
