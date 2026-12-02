package ondemand

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

func od(id string, ttl time.Duration) config.OnDemand {
	return config.OnDemand{ID: id, Domain: id + ".example.com", Aliases: []string{"alt-" + id + ".example.com"},
		Enabled: true, Origin: "https://origin.example.com/base", Root: "/mnt2/od/" + id,
		TTL: config.Duration{Duration: ttl}, TLS: config.OnDemandTLS{Mode: "none"}}
}

func confOpts() ConfOptions {
	return ConfOptions{FetcherAddr: "127.0.0.1:8301", LogDir: "/var/log/nginx/mirrord", ProxyReadTimeout: time.Hour,
		CertExists: func(string) bool { return false }}
}

const wantClassic = `# managed by mirrord — instant mirror pypi (generated from ondemand.yaml; do not edit)
server {
    listen 80;
    server_name pypi.example.com alt-pypi.example.com;
    root /mnt2/od/pypi;
    autoindex off;
    access_log /var/log/nginx/mirrord/pypi.log od_hitmiss;

    # ACME HTTP-01 challenge, before anything reaches the fetcher
    location /.well-known/acme-challenge/ { alias /var/www/mirrord-acme/.well-known/acme-challenge/; }

    # a partial download is never served, even if left on disk
    location ~ \.od-tmp- { return 404; }

    # internal delivery after the fetcher stored the file (X-Accel-Redirect)
    location /__od-static/pypi/ {
        internal;
        alias /mnt2/od/pypi/;
    }

    # ttl 0: a cached file is served by nginx alone; a miss goes to the fetcher
    location / {
        try_files $uri @miss;
    }

    location @miss {
        internal;
        proxy_pass http://127.0.0.1:8301;
        proxy_set_header X-OD-Mirror pypi;
        proxy_http_version 1.1;
        proxy_connect_timeout 10s;
        proxy_read_timeout 3600s;
        proxy_buffering off;
    }
}
`

func TestRenderVhostClassic(t *testing.T) {
	got, err := RenderVhost(od("pypi", 0), confOpts())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantClassic {
		t.Fatalf("got:\n%s\nwant:\n%s", got, wantClassic)
	}
}

func TestRenderVhostVariants(t *testing.T) {
	cases := []struct {
		name    string
		mut     func(*config.OnDemand, *ConfOptions)
		want    []string
		notWant []string
	}{
		{"ttl > 0 sends everything to the fetcher", func(o *config.OnDemand, _ *ConfOptions) { o.TTL.Duration = time.Hour },
			[]string{"    location / {\n        proxy_pass http://127.0.0.1:8301;\n        proxy_set_header X-OD-Mirror pypi;"},
			[]string{"try_files", "@miss"}},
		{"proxy_read_timeout configurable", func(_ *config.OnDemand, c *ConfOptions) { c.ProxyReadTimeout = 90 * time.Second },
			[]string{"proxy_read_timeout 90s;"}, nil},
		{"manual tls", func(o *config.OnDemand, _ *ConfOptions) {
			o.TLS = config.OnDemandTLS{Mode: "manual", Cert: "/etc/ssl/od.crt", Key: "/etc/ssl/od.key"}
		}, []string{"    listen 80;\n    listen 443 ssl;\n    ssl_certificate /etc/ssl/od.crt;\n    ssl_certificate_key /etc/ssl/od.key;\n"}, nil},
		{"acme without an issued cert: http only", func(o *config.OnDemand, _ *ConfOptions) { o.TLS.Mode = "acme" },
			nil, []string{"443", "ssl_certificate"}},
		{"acme with an issued cert", func(o *config.OnDemand, c *ConfOptions) {
			o.TLS.Mode = "acme"
			c.CertExists = func(string) bool { return true }
		}, []string{"ssl_certificate /etc/nginx/ssl/pypi.example.com_EC256/fullchain.cer;", "ssl_certificate_key /etc/nginx/ssl/pypi.example.com_EC256/private.key;"}, nil},
		{"ipv6 fetcher and listen", func(_ *config.OnDemand, c *ConfOptions) { c.FetcherAddr = "[::1]:8301"; c.ListenHTTP = "[::1]:8080" },
			[]string{"proxy_pass http://[::1]:8301;", "listen [::1]:8080;"}, nil},
		{"unix socket fetcher", func(_ *config.OnDemand, c *ConfOptions) { c.FetcherAddr = "unix:/run/mirrord-fetcher/fetch.sock" },
			[]string{"proxy_pass http://unix:/run/mirrord-fetcher/fetch.sock:;"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, opt := od("pypi", 0), confOpts()
			c.mut(&o, &opt)
			got, err := RenderVhost(o, opt)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !strings.Contains(string(got), w) {
					t.Errorf("missing %q in\n%s", w, got)
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(string(got), w) {
					t.Errorf("unexpected %q in\n%s", w, got)
				}
			}
		})
	}
}

func TestRenderVhostRejects(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*config.OnDemand, *ConfOptions)
	}{
		{"root with space", func(o *config.OnDemand, _ *ConfOptions) { o.Root = "/mnt2/a b" }},
		{"root with semicolon", func(o *config.OnDemand, _ *ConfOptions) { o.Root = "/mnt2/a;}server{" }},
		{"root with dollar", func(o *config.OnDemand, _ *ConfOptions) { o.Root = "/mnt2/$host" }},
		{"root dotdot", func(o *config.OnDemand, _ *ConfOptions) { o.Root = "/mnt2/../etc" }},
		{"alias injection", func(o *config.OnDemand, _ *ConfOptions) { o.Aliases = []string{"a.example.com;\n include /etc/passwd"} }},
		{"bad id", func(o *config.OnDemand, _ *ConfOptions) { o.ID = "a b" }},
		{"log dir", func(_ *config.OnDemand, c *ConfOptions) { c.LogDir = "/var/log/x y" }},
		{"fetcher host name", func(_ *config.OnDemand, c *ConfOptions) { c.FetcherAddr = "localhost:8301" }},
		{"fetcher socket injection", func(_ *config.OnDemand, c *ConfOptions) { c.FetcherAddr = "unix:/run/x.sock;}server{" }},
		{"listen injection", func(_ *config.OnDemand, c *ConfOptions) { c.ListenHTTP = "80; include /x" }},
		{"cert path", func(o *config.OnDemand, _ *ConfOptions) {
			o.TLS = config.OnDemandTLS{Mode: "manual", Cert: "/etc/ssl/a crt", Key: "/etc/ssl/k"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, opt := od("pypi", 0), confOpts()
			c.mut(&o, &opt)
			if out, err := RenderVhost(o, opt); err == nil {
				t.Fatalf("accepted:\n%s", out)
			}
		})
	}
}

func TestLogFormatSnippet(t *testing.T) {
	got := string(RenderLogFormat())
	want := `log_format od_hitmiss '$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent" ua="$upstream_addr" rt=$request_time urt="$upstream_response_time"';`
	if !strings.HasPrefix(got, ManagedMarker) || !strings.Contains(got, want) {
		t.Fatalf("got %q", got)
	}
}

// ---- Apply with a fake nginx ----

type fakeNginx struct {
	calls   [][]string
	failT   bool
	failRel bool
	seen    map[string]string // conf dir content at the -t call
	dir     string
}

func (f *fakeNginx) run(_ context.Context, bin string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{bin}, args...))
	if slices.Contains(args, "-t") {
		f.seen = map[string]string{}
		ents, _ := os.ReadDir(f.dir)
		for _, e := range ents {
			b, _ := os.ReadFile(filepath.Join(f.dir, e.Name()))
			f.seen[e.Name()] = string(b)
		}
		if f.failT {
			return []byte("nginx: [emerg] unknown directive"), errors.New("exit status 1")
		}
	}
	if slices.Contains(args, "reload") && f.failRel {
		return []byte("nginx: [error] invalid PID"), errors.New("exit status 1")
	}
	return nil, nil
}

func applyCfg(dir string, ods ...config.OnDemand) *config.Config {
	c := &config.Config{OnDemand: ods}
	c.Global.NginxBin = "/usr/sbin/nginx"
	c.Global.Nginx.ConfDir = dir
	c.Global.Nginx.LogDir = "/var/log/nginx/mirrord"
	c.Global.Nginx.FetcherAddr = "127.0.0.1:8301"
	c.Global.Nginx.ProxyReadTimeout.Duration = time.Hour
	return c
}

func TestApply(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "conf")
	f := &fakeNginx{dir: dir}
	opt := ApplyOptions{Run: f.run, Args: []string{"-p", "/x"}, Conf: ConfOptions{CertExists: func(string) bool { return false }}}
	ctx := context.Background()

	// Nothing configured: nothing written, nginx not run.
	res, err := Apply(ctx, applyCfg(dir), opt)
	if err != nil || res.Changed() || len(f.calls) != 0 {
		t.Fatalf("empty: %+v %v %v", res, err, f.calls)
	}
	// Two mirrors: vhosts + log format, -t then reload.
	cfg := applyCfg(dir, od("a", 0), od("b", time.Hour))
	res, err = Apply(ctx, cfg, opt)
	if err != nil || !res.Reloaded {
		t.Fatal(res, err)
	}
	if want := []string{LogFormatFile, "ondemand-a.conf", "ondemand-b.conf"}; !slices.Equal(res.Written, want) {
		t.Fatalf("written %v", res.Written)
	}
	if want := [][]string{{"/usr/sbin/nginx", "-p", "/x", "-t", "-q"}, {"/usr/sbin/nginx", "-p", "/x", "-s", "reload"}}; !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Fatalf("calls %v", f.calls)
	}
	if len(f.seen) != 3 {
		t.Fatalf("nginx -t saw %v (temp files must not be left)", f.seen)
	}
	// Unchanged: no nginx run.
	f.calls = nil
	if res, err = Apply(ctx, cfg, opt); err != nil || res.Changed() || len(f.calls) != 0 {
		t.Fatalf("unchanged: %+v %v %v", res, err, f.calls)
	}
	// A foreign file is never touched; disabling b keeps its vhost (cached
	// files are still served) but refuses misses without the fetcher.
	foreign := filepath.Join(dir, "ondemand-zz.conf")
	if err := os.WriteFile(foreign, []byte("# hand written\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.OnDemand[1].Enabled = false
	res, err = Apply(ctx, cfg, opt)
	if err != nil || !slices.Equal(res.Written, []string{"ondemand-b.conf"}) || len(res.Removed) != 0 {
		t.Fatalf("disable: %+v %v", res, err)
	}
	vb, _ := os.ReadFile(filepath.Join(dir, "ondemand-b.conf"))
	if !strings.Contains(string(vb), "try_files $uri @miss;") || !strings.Contains(string(vb), "return 404;") ||
		strings.Contains(string(vb), "proxy_pass") {
		t.Fatalf("disabled vhost:\n%s", vb)
	}
	// Deleting b from the config removes its vhost.
	cfg.OnDemand = cfg.OnDemand[:1]
	res, err = Apply(ctx, cfg, opt)
	if err != nil || !slices.Equal(res.Removed, []string{"ondemand-b.conf"}) || len(res.Written) != 0 {
		t.Fatalf("delete: %+v %v", res, err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("foreign file removed")
	}
	// nginx -t fails: everything rolled back, reload never attempted.
	before := dirContent(t, dir)
	f.calls, f.failT = nil, true
	cfg.OnDemand[0].Root = "/mnt2/od/changed"
	cfg.OnDemand = append(cfg.OnDemand, od("c", 0))
	if _, err := Apply(ctx, cfg, opt); err == nil || !strings.Contains(err.Error(), "unknown directive") {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 1 || !strings.Contains(f.seen["ondemand-a.conf"], "/mnt2/od/changed") {
		t.Fatalf("calls %v seen %v", f.calls, f.seen)
	}
	if after := dirContent(t, dir); !mapsEqual(before, after) {
		t.Fatalf("not rolled back:\n%v\n%v", before, after)
	}
	// Reload fails: rolled back too.
	f.failT, f.failRel = false, true
	if _, err := Apply(ctx, cfg, opt); err == nil || !strings.Contains(err.Error(), "reload") {
		t.Fatalf("err = %v", err)
	}
	if after := dirContent(t, dir); !mapsEqual(before, after) {
		t.Fatal("not rolled back after reload failure")
	}
	// A foreign file with a managed name is refused, not overwritten.
	f.failRel = false
	cfg.OnDemand = []config.OnDemand{od("zz", 0)}
	if _, err := Apply(ctx, cfg, opt); err == nil || !strings.Contains(err.Error(), "not managed") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(foreign); string(b) != "# hand written\n" {
		t.Fatal("foreign file overwritten")
	}
}

func dirContent(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out[e.Name()] = string(b)
	}
	return out
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
