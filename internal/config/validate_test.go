package config

import (
	"errors"
	"strings"
	"testing"
)

// validConfig returns a config that passes Validate; tests break one field each.
func validConfig(t *testing.T) *Config {
	t.Helper()
	c, err := Parse("", []byte(`
webroot: /mnt/mirror.hostbaran.com
site_url: https://mirror.hostbaran.com
rsync_url: rsync://mirror.hostbaran.com/
volumes:
  - {id: mnt, mount: /mnt, uuid: 0b9c6f2e-1111-4a3b-9c1d-0123456789ab}
  - {id: mnt2, mount: /mnt2}
notify:
  telegram: {token_file: /etc/mirrord/tg, chat_ids: [1]}
  smtp: {host: smtp.example.com, username: u, password_file: /etc/mirrord/pw, from: a@example.com, to: [b@example.com]}
`), []byte(`
mirrors:
  - id: ubuntu
    name: "اوبونتو Ubuntu"
    category: debian
    volume: mnt
    path: /mnt/ubuntu
    enabled: true
    upstreams: ["rsync://archive.ubuntu.com/ubuntu/"]
    schedule: "10 */6 * * *"
    profile: script
    script: /root/archive.sh
    health: {kind: apt}
  - id: debian
    name: Debian
    category: debian
    volume: mnt2
    path: /mnt2/debian
    enabled: true
    upstreams: ["rsync://ftp.tr.debian.org/debian/", "rsync://deb.example.org:8873/debian/"]
    schedule: "7 */12 * * *"
    profile: legacy-debian
    excludes: [".~tmp~", "*.iso", "[abc]/x?"]
    bwlimit: 10M
    legacy_lock: /var/run/debian_rsync.lock
    trace: {file: project/trace/mirror.hostbaran.com, hostname: mirror.hostbaran.com}
    health: {kind: apt}
`), []byte(`
mirrors:
  - id: repo-example-com
    domain: repo.mirror.example.com
    aliases: [r2.mirror.example.com]
    enabled: true
    origin: https://repo.example.com:8443/base/path
    redirect_hosts: [cdn.example.net]
    root: /mnt2/od/repo
    tls: {mode: manual, cert: /etc/ssl/a.pem, key: /etc/ssl/a.key}
`))
	if err != nil {
		t.Fatalf("base config invalid: %v", err)
	}
	return c
}

func TestValidConfig(t *testing.T) {
	c := validConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidationErrors(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(c *Config)
		want   string // substring incl. file and field path
	}{
		{"bad volume id", func(c *Config) { c.Global.Volumes[0].ID = "Mnt" }, "mirrord.yaml: volumes[0].id"},
		{"dup volume id", func(c *Config) { c.Global.Volumes[1].ID = "mnt" }, "volumes[1].id: duplicate"},
		{"nested volume", func(c *Config) { c.Global.Volumes[1].Mount = "/mnt/inner" }, "volumes[1].mount: \"/mnt/inner\" overlaps"},
		{"relative mount", func(c *Config) { c.Global.Volumes[1].Mount = "mnt2" }, "volumes[1].mount"},
		{"root mount", func(c *Config) { c.Global.Volumes[1].Mount = "/" }, "root filesystem"},
		{"placeholder uuid", func(c *Config) { c.Global.Volumes[0].UUID = "REPLACE-ME" }, "volumes[0].uuid"},
		{"crit below warn", func(c *Config) { c.Global.Volumes[0].CritPct = 80 }, "volumes[0].crit_pct"},
		{"warn pct range", func(c *Config) { c.Global.Volumes[0].WarnPct = 100 }, "volumes[0].warn_pct"},
		{"bad timezone", func(c *Config) { c.Global.Timezone = "Mars/Base" }, "mirrord.yaml: timezone"},
		{"bad site url", func(c *Config) { c.Global.SiteURL = "http://x.example.com" }, "site_url"},
		{"rsync url slash", func(c *Config) { c.Global.RsyncURL = "rsync://mirror.example.com" }, "rsync_url"},
		{"bad fetcher addr", func(c *Config) { c.Global.Nginx.FetcherAddr = "localhost" }, "nginx.fetcher_addr"},
		{"relative fetcher socket", func(c *Config) { c.Global.Nginx.FetcherAddr = "unix:run/f.sock" }, "nginx.fetcher_addr"},
		{"fetcher socket charset", func(c *Config) { c.Global.Nginx.FetcherAddr = "unix:/run/f;x.sock" }, "nginx.fetcher_addr"},
		{"bad panel user", func(c *Config) { c.Global.PanelUser = "Root User" }, "panel_user"},
		{"unclean state dir", func(c *Config) { c.Global.StateDir = "/var/lib/../lib/mirrord" }, "state_dir"},
		{"max_global 0", func(c *Config) { c.Global.Limits.MaxGlobal = 0 }, "limits.max_global"},
		{"telegram no chats", func(c *Config) { c.Global.Notify.Telegram.ChatIDs = nil }, "notify.telegram.chat_ids"},
		{"smtp bad from", func(c *Config) { c.Global.Notify.SMTP.From = "x\r\nBcc: y@z.com" }, "notify.smtp.from"},
		{"smtp bad to", func(c *Config) { c.Global.Notify.SMTP.To = []string{"nobody"} }, "notify.smtp.to[0]"},

		{"bad mirror id", func(c *Config) { c.Mirrors[1].ID = "-debian" }, "mirrors.yaml: mirrors[1].id"},
		{"dup mirror id", func(c *Config) { c.Mirrors[1].ID = "ubuntu" }, "mirrors[1].id: duplicate"},
		{"name newline", func(c *Config) { c.Mirrors[1].Name = "Deb\nian" }, "mirrors[1].name"},
		{"name empty", func(c *Config) { c.Mirrors[1].Name = " " }, "mirrors[1].name"},
		{"bad category", func(c *Config) { c.Mirrors[1].Category = "linux" }, "mirrors[1].category"},
		{"unknown volume", func(c *Config) { c.Mirrors[1].Volume = "mnt9" }, "mirrors[1].volume"},
		{"path not under volume (separator)", func(c *Config) { c.Mirrors[1].Volume = "mnt" }, "mirrors[1].path: \"/mnt2/debian\" is not under volume mnt"},
		{"path equals mount", func(c *Config) { c.Mirrors[1].Path = "/mnt2" }, "mirrors[1].path"},
		{"path unclean", func(c *Config) { c.Mirrors[1].Path = "/mnt2/debian/" }, "mirrors[1].path"},
		{"path dotdot", func(c *Config) { c.Mirrors[1].Path = "/mnt2/../etc" }, "mirrors[1].path"},
		{"nested mirror paths", func(c *Config) { c.Mirrors[1].Volume = "mnt"; c.Mirrors[1].Path = "/mnt/ubuntu/pool" }, "mirrors[1].path: \"/mnt/ubuntu/pool\" overlaps mirror \"ubuntu\""},
		{"path is webroot", func(c *Config) { c.Mirrors[1].Volume = "mnt"; c.Mirrors[1].Path = "/mnt/mirror.hostbaran.com" }, "overlaps the webroot"},
		{"no upstreams", func(c *Config) { c.Mirrors[1].Upstreams = nil }, "mirrors[1].upstreams: at least one"},
		{"https upstream", func(c *Config) { c.Mirrors[1].Upstreams[1] = "https://deb.example.org/debian/" }, "mirrors[1].upstreams[1]: \"https://deb.example.org/debian/\": https upstreams are only allowed"},
		{"host::module upstream", func(c *Config) { c.Mirrors[1].Upstreams[0] = "ftp.fau.de::gentoo" }, "mirrors[1].upstreams[0]"},
		{"upstream with space", func(c *Config) { c.Mirrors[1].Upstreams[0] = "rsync://a.example.com/x y" }, "mirrors[1].upstreams[0]"},
		{"upstream injection", func(c *Config) { c.Mirrors[1].Upstreams[0] = "rsync://a.example.com/x;rm" }, "mirrors[1].upstreams[0]"},
		{"dup upstream", func(c *Config) { c.Mirrors[1].Upstreams[1] = c.Mirrors[1].Upstreams[0] }, "mirrors[1].upstreams[1]: duplicate"},
		{"bad cron", func(c *Config) { c.Mirrors[1].Schedule = "7 */12 * *" }, "mirrors[1].schedule"},
		{"cron descriptor", func(c *Config) { c.Mirrors[1].Schedule = "@hourly" }, "mirrors[1].schedule"},
		{"unknown profile", func(c *Config) { c.Mirrors[1].Profile = "custom" }, "mirrors[1].profile"},
		{"script outside allow-list", func(c *Config) { c.Mirrors[0].Script = "/tmp/archive.sh" }, "mirrors[0].script"},
		{"script prefix trick", func(c *Config) { c.Mirrors[0].Script = "/rootkit/archive.sh" }, "mirrors[0].script"},
		{"script relative", func(c *Config) { c.Mirrors[0].Script = "archive.sh" }, "mirrors[0].script"},
		{"script unclean", func(c *Config) { c.Mirrors[0].Script = "/root/../tmp/x.sh" }, "mirrors[0].script"},
		{"script with excludes", func(c *Config) { c.Mirrors[0].Excludes = []string{"x"} }, "mirrors[0].excludes: not supported"},
		{"script on rsync profile", func(c *Config) { c.Mirrors[1].Script = "/root/x.sh" }, "mirrors[1].script: only allowed"},
		{"exclude with space", func(c *Config) { c.Mirrors[1].Excludes[0] = "a b" }, "mirrors[1].excludes[0]"},
		{"exclude option injection", func(c *Config) { c.Mirrors[1].Excludes[0] = "x --rsh=sh" }, "mirrors[1].excludes[0]"},
		{"exclude quote", func(c *Config) { c.Mirrors[1].Excludes[1] = "'x'" }, "mirrors[1].excludes[1]"},
		{"delete not allowed", func(c *Config) { c.Mirrors[1].Delete = DeleteDuring }, "mirrors[1].delete"},
		{"delete unknown", func(c *Config) { c.Mirrors[1].Delete = "before" }, "mirrors[1].delete"},
		{"bwlimit tiny", func(c *Config) { c.Mirrors[1].Bwlimit = 100 }, "mirrors[1].bwlimit"},
		{"io_timeout > timeout", func(c *Config) { c.Mirrors[1].Timeout.Duration = 5 * 60e9; c.Mirrors[1].IOTimeout.Duration = 10 * 60e9 }, "mirrors[1].io_timeout"},
		{"io_timeout fractional", func(c *Config) { c.Mirrors[1].IOTimeout.Duration = 1500e6 }, "mirrors[1].io_timeout"},
		{"priority range", func(c *Config) { c.Mirrors[1].Priority = 100 }, "mirrors[1].priority"},
		{"legacy lock relative", func(c *Config) { c.Mirrors[1].LegacyLock = "debian.lock" }, "mirrors[1].legacy_lock"},
		{"trace escapes", func(c *Config) { c.Mirrors[1].Trace.File = "../trace" }, "mirrors[1].trace.file"},
		{"trace absolute", func(c *Config) { c.Mirrors[1].Trace.File = "/etc/passwd" }, "mirrors[1].trace.file"},
		{"trace hostname", func(c *Config) { c.Mirrors[1].Trace.Hostname = "bad host" }, "mirrors[1].trace.hostname"},
		{"health kind", func(c *Config) { c.Mirrors[1].Health.Kind = "rpm" }, "mirrors[1].health.kind"},
		{"web name dup", func(c *Config) { c.Mirrors[1].WebName = "ubuntu" }, "mirrors[1].web_name: duplicate"},
		{"web name slash", func(c *Config) { c.Mirrors[1].WebName = "a/b" }, "mirrors[1].web_name"},
		{"web name of the English pages", func(c *Config) { c.Mirrors[1].WebName = "en" }, "mirrors[1].web_name: \"en\" is reserved"},
		{"web name of the site's about pages", func(c *Config) { c.Mirrors[1].WebName = "About" }, "mirrors[1].web_name: \"About\" is reserved"},

		{"od bad id", func(c *Config) { c.OnDemand[0].ID = "repo.example.com" }, "ondemand.yaml: mirrors[0].id"},
		{"od bad domain", func(c *Config) { c.OnDemand[0].Domain = "repo_example" }, "mirrors[0].domain"},
		{"od uppercase domain", func(c *Config) { c.OnDemand[0].Domain = "Repo.Example.com" }, "mirrors[0].domain"},
		{"od alias dup", func(c *Config) { c.OnDemand[0].Aliases = []string{"repo.mirror.example.com"} }, "mirrors[0].aliases[0]: \"repo.mirror.example.com\" is already used"},
		{"od http origin", func(c *Config) { c.OnDemand[0].Origin = "http://repo.example.com" }, "mirrors[0].origin"},
		{"od origin userinfo", func(c *Config) { c.OnDemand[0].Origin = "https://u:p@repo.example.com" }, "mirrors[0].origin"},
		{"od origin query", func(c *Config) { c.OnDemand[0].Origin = "https://repo.example.com/?a=b" }, "mirrors[0].origin"},
		{"od redirect host", func(c *Config) { c.OnDemand[0].RedirectHosts = []string{"*.cdn.net"} }, "mirrors[0].redirect_hosts[0]"},
		{"od root outside volume", func(c *Config) { c.OnDemand[0].Root = "/srv/od" }, "mirrors[0].root: \"/srv/od\" is not under any volume"},
		{"od root is mount", func(c *Config) { c.OnDemand[0].Root = "/mnt2" }, "mirrors[0].root"},
		{"od root overlaps mirror", func(c *Config) { c.OnDemand[0].Root = "/mnt2/debian/od" }, "overlaps synced mirror \"debian\""},
		{"od fetch_connections 17", func(c *Config) { c.OnDemand[0].FetchConnections = 17 }, "mirrors[0].fetch_connections: 17 out of range 1..16"},
		{"od fetch_connections 0", func(c *Config) { c.OnDemand[0].FetchConnections = 0 }, "mirrors[0].fetch_connections"},
		{"od max_concurrent", func(c *Config) { c.OnDemand[0].MaxConcurrent = 33 }, "mirrors[0].max_concurrent"},
		{"od max_file_mb", func(c *Config) { c.OnDemand[0].MaxFileMB = 70000 }, "mirrors[0].max_file_mb"},
		{"od max_cache_mb", func(c *Config) { c.OnDemand[0].MaxCacheMB = -1 }, "mirrors[0].max_cache_mb"},
		{"od parallel_min_mb", func(c *Config) { c.OnDemand[0].ParallelMinMB = 2048 }, "mirrors[0].parallel_min_mb"},
		{"od ttl", func(c *Config) { c.OnDemand[0].TTL.Duration = 400 * day }, "mirrors[0].ttl"},
		{"od tls mode", func(c *Config) { c.OnDemand[0].TLS.Mode = "auto" }, "mirrors[0].tls.mode"},
		{"od manual tls missing key", func(c *Config) { c.OnDemand[0].TLS.Key = "" }, "mirrors[0].tls.key"},
		{"od none with cert", func(c *Config) { c.OnDemand[0].TLS.Mode = "none" }, "mirrors[0].tls: cert/key must be empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig(t)
			tt.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v\nwant error containing %q", err, tt.want)
			}
		})
	}
}

func TestValidationReportsAllErrors(t *testing.T) {
	c := validConfig(t)
	c.Mirrors[0].Category = "x"
	c.Mirrors[1].Upstreams[0] = "ftp://x"
	c.OnDemand[0].FetchConnections = 99
	err := c.Validate()
	var fes []*FieldError
	for _, e := range flatten(err) {
		var fe *FieldError
		if errors.As(e, &fe) {
			fes = append(fes, fe)
		}
	}
	if len(fes) != 3 {
		t.Fatalf("want 3 field errors, got %d: %v", len(fes), err)
	}
	if fes[1].File != MirrorsFileName || fes[1].Path != "mirrors[1].upstreams[0]" {
		t.Errorf("second error located at %s %s", fes[1].File, fes[1].Path)
	}
}

func flatten(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, flatten(e)...)
		}
		return out
	}
	if err == nil {
		return nil
	}
	return []error{err}
}

func TestUnder(t *testing.T) {
	tests := []struct {
		path, dir string
		want      bool
	}{
		{"/mnt/x", "/mnt", true},
		{"/mnt2/x", "/mnt", false},
		{"/mnt", "/mnt", false},
		{"/mnt/a/b", "/mnt/a", true},
		{"/x", "/", true},
		{"/", "/", false},
	}
	for _, tt := range tests {
		if got := Under(tt.path, tt.dir); got != tt.want {
			t.Errorf("Under(%q, %q) = %v", tt.path, tt.dir, got)
		}
	}
}

func TestOnDemandHTTPOriginNeedsInsecure(t *testing.T) {
	for _, tc := range []struct {
		origin   string
		insecure bool
		ok       bool
	}{
		{"https://repo.example.com", false, true},
		{"http://repo.example.com", false, false},
		{"http://repo.example.com", true, true}, // old allow_insecure_origin
		{"ftp://repo.example.com", true, false},
	} {
		c := validConfig(t)
		c.OnDemand[0].Origin = tc.origin
		c.OnDemand[0].InsecureTLS = tc.insecure
		err := c.Validate()
		if (err == nil) != tc.ok {
			t.Errorf("origin %s insecure=%v: err=%v, want ok=%v", tc.origin, tc.insecure, err, tc.ok)
		}
	}
}
