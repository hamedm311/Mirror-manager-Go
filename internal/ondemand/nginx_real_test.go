package ondemand

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

const realNginx = "/usr/sbin/nginx"

// privateNginx is a test nginx with its prefix, config, logs and pid in a
// temp dir, including the generated conf dir inside http{}. Never touches
// the system nginx.
type privateNginx struct {
	dir, conf, confDir, logDir string
	args                       []string // -p/-c/-e for -t and -s reload
	cmd                        *exec.Cmd
}

func newPrivateNginx(t *testing.T) *privateNginx {
	t.Helper()
	if os.Getenv("MIRRORD_NO_NGINX") == "1" {
		t.Skip("MIRRORD_NO_NGINX=1")
	}
	if _, err := os.Stat(realNginx); err != nil {
		t.Skip("nginx not installed")
	}
	dir := t.TempDir()
	n := &privateNginx{dir: dir, conf: filepath.Join(dir, "nginx.conf"), confDir: filepath.Join(dir, "conf.d"), logDir: filepath.Join(dir, "logs")}
	for _, d := range []string{n.confDir, n.logDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	main := fmt.Sprintf(`pid %[1]s/nginx.pid;
error_log %[1]s/error.log;
worker_processes 1;
events { worker_connections 64; }
http {
    access_log off;
    client_body_temp_path %[1]s/body;
    proxy_temp_path %[1]s/proxy;
    fastcgi_temp_path %[1]s/fastcgi;
    uwsgi_temp_path %[1]s/uwsgi;
    scgi_temp_path %[1]s/scgi;
    include %[2]s/*.conf;
}
`, dir, n.confDir)
	if err := os.WriteFile(n.conf, []byte(main), 0o600); err != nil {
		t.Fatal(err)
	}
	n.args = []string{"-p", dir, "-c", n.conf, "-e", filepath.Join(dir, "error.log")}
	return n
}

func (n *privateNginx) start(t *testing.T, addr string) {
	t.Helper()
	n.cmd = exec.Command(realNginx, append(n.args, "-g", "daemon off;")...)
	n.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stderr bytes.Buffer
	n.cmd.Stderr = &stderr
	if err := n.cmd.Start(); err != nil {
		t.Skipf("cannot start nginx: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-n.cmd.Process.Pid, syscall.SIGKILL)
		_ = n.cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			el, _ := os.ReadFile(filepath.Join(n.dir, "error.log"))
			t.Fatalf("nginx did not start: %s %s", stderr.String(), el)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// fakeFetcher stores "content of <path>" under root and answers with
// X-Accel-Redirect, like the real fetcher.
type fakeFetcher struct {
	root string
	hits atomic.Int64
	srv  *httptest.Server
}

func newFakeFetcher(t *testing.T, root string) *fakeFetcher { return newFakeFetcherOn(t, root, nil) }

// newFakeFetcherOn serves on ln (nil: a loopback TCP port).
func newFakeFetcherOn(t *testing.T, root string, ln net.Listener) *fakeFetcher {
	f := &fakeFetcher{root: root}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		id := r.Header.Get("X-OD-Mirror")
		if id == "" || strings.Contains(r.URL.Path, "..") {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		p := filepath.Join(root, filepath.FromSlash(r.URL.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if _, err := os.Stat(p); err != nil {
			_ = os.WriteFile(p, []byte("content of "+r.URL.Path), 0o644)
		}
		w.Header().Set("X-Accel-Redirect", StaticPrefix+id+r.URL.Path)
	}))
	if ln != nil {
		f.srv.Listener.Close()
		f.srv.Listener = ln
	}
	f.srv.Start()
	t.Cleanup(f.srv.Close)
	return f
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRealNginx(t *testing.T) {
	n := newPrivateNginx(t)
	root := filepath.Join(n.dir, "cache")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	ff := newFakeFetcher(t, root)
	addr := freeAddr(t)
	o := od("pkgs", 0)
	o.Root = root
	cfg := applyCfg(n.confDir, o)
	cfg.Global.NginxBin = realNginx
	cfg.Global.Nginx.LogDir = n.logDir
	cfg.Global.Nginx.FetcherAddr = strings.TrimPrefix(ff.srv.URL, "http://")
	opt := ApplyOptions{Args: n.args, Conf: ConfOptions{ListenHTTP: addr, AcmeRoot: filepath.Join(n.dir, "acme"),
		CertExists: func(string) bool { return false }},
		// The first apply happens before nginx runs: -t only, no reload target yet.
		Run: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			if args[len(args)-1] == "reload" {
				return nil, nil
			}
			return ExecRunner(ctx, bin, args...)
		}}
	ctx := context.Background()
	if _, err := Apply(ctx, cfg, opt); err != nil {
		t.Fatalf("apply (nginx -t must accept the generated conf): %v", err)
	}
	n.start(t, addr)
	base := "http://" + addr

	// Classic: miss → fetcher → accel; the second request never reaches the fetcher.
	for i := range 2 {
		code, body := get(t, base+"/pool/a.deb")
		if code != 200 || body != "content of /pool/a.deb" {
			t.Fatalf("request %d: %d %q", i, code, body)
		}
	}
	if h := ff.hits.Load(); h != 1 {
		t.Fatalf("fetcher hits = %d, want 1", h)
	}
	if code, _ := get(t, base+"/missing"); code != 404 {
		t.Fatalf("missing: %d", code)
	}
	if err := os.WriteFile(filepath.Join(root, ".od-tmp-x.part"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, base+"/.od-tmp-x.part"); code != 404 {
		t.Fatalf("temp file served: %d", code)
	}
	if code, _ := get(t, base+"/__od-static/pkgs/pool/a.deb"); code != 404 {
		t.Fatalf("internal location reachable: %d", code)
	}
	if err := os.MkdirAll(filepath.Join(n.dir, "acme/.well-known/acme-challenge"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(n.dir, "acme/.well-known/acme-challenge/tok"), []byte("acme-ok"), 0o644)
	before := ff.hits.Load()
	if code, body := get(t, base+"/.well-known/acme-challenge/tok"); code != 200 || body != "acme-ok" || ff.hits.Load() != before {
		t.Fatalf("acme: %d %q", code, body)
	}

	// Switch to ttl > 0 through the real nginx -t + reload: every request
	// now goes to the fetcher, bytes still come from disk via accel.
	cfg.OnDemand[0].TTL.Duration = time.Hour
	opt.Run = nil
	res, err := Apply(ctx, cfg, opt)
	if err != nil || !res.Reloaded {
		t.Fatalf("apply ttl: %+v %v", res, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		before := ff.hits.Load()
		code, body := get(t, base+"/pool/a.deb")
		if code != 200 || body != "content of /pool/a.deb" {
			t.Fatalf("ttl request: %d %q", code, body)
		}
		if ff.hits.Load() == before+1 {
			break // routed to the fetcher: the reload took effect
		}
		if time.Now().After(deadline) {
			t.Fatal("ttl > 0 vhost never routed a cached file to the fetcher")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// A configuration nginx rejects (manual TLS with a missing certificate)
	// is rolled back and the running config keeps serving.
	good, _ := os.ReadFile(filepath.Join(n.confDir, ConfName("pkgs")))
	cfg.OnDemand[0].TLS = config.OnDemandTLS{Mode: "manual", Cert: filepath.Join(n.dir, "no.crt"), Key: filepath.Join(n.dir, "no.key")}
	if _, err := Apply(ctx, cfg, opt); err == nil {
		t.Fatal("nginx -t accepted a missing certificate")
	}
	if now, _ := os.ReadFile(filepath.Join(n.confDir, ConfName("pkgs"))); !bytes.Equal(now, good) {
		t.Fatal("vhost not rolled back")
	}
	if code, _ := get(t, base+"/pool/a.deb"); code != 200 {
		t.Fatalf("after rollback: %d", code)
	}

	// The od_hitmiss access log feeds the stats ingester: the classic phase
	// had 1 miss + 1 hit for /pool/a.deb.
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	in := &Ingester{Store: st}
	logPath := AccessLogPath(n.logDir, "pkgs")
	var lines int
	for deadline := time.Now().Add(5 * time.Second); ; {
		lines, err = in.IngestAccess(ctx, "pkgs", logPath)
		if err != nil {
			t.Fatal(err)
		}
		if lines > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	rows, err := st.ListOndemandStats(ctx, "pkgs", 0)
	if err != nil || len(rows) == 0 {
		t.Fatalf("stats: %v %v", rows, err)
	}
	var hits, misses int64
	for _, r := range rows {
		hits += r.Hits
		misses += r.Misses
	}
	if hits < 2 || misses < 3 { // hits: 2nd classic GET + acme; misses: 1st GET, /missing, ttl GETs …
		raw, _ := os.ReadFile(logPath)
		t.Fatalf("hits %d misses %d from log:\n%s", hits, misses, raw)
	}
}

// TestRealNginxUnixSocketFetcher: the generated vhost reaches a fetcher on a
// unix socket (the default nginx.fetcher_addr), which no other local user
// can squat the way a loopback TCP port can be.
func TestRealNginxUnixSocketFetcher(t *testing.T) {
	n := newPrivateNginx(t)
	root := filepath.Join(n.dir, "cache")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("", "odsock") // short: sun_path is 108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "fetch.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ff := newFakeFetcherOn(t, root, ln)
	addr := freeAddr(t)
	o := od("pkgs", 0)
	o.Root = root
	cfg := applyCfg(n.confDir, o)
	cfg.Global.NginxBin = realNginx
	cfg.Global.Nginx.LogDir = n.logDir
	cfg.Global.Nginx.FetcherAddr = "unix:" + sock
	opt := ApplyOptions{Args: n.args, Conf: ConfOptions{ListenHTTP: addr, AcmeRoot: filepath.Join(n.dir, "acme"),
		CertExists: func(string) bool { return false }},
		Run: func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			if args[len(args)-1] == "reload" {
				return nil, nil
			}
			return ExecRunner(ctx, bin, args...)
		}}
	if _, err := Apply(context.Background(), cfg, opt); err != nil {
		t.Fatalf("apply: %v", err)
	}
	conf, _ := os.ReadFile(filepath.Join(n.confDir, ConfName("pkgs")))
	if !strings.Contains(string(conf), "proxy_pass http://unix:"+sock+":;") {
		t.Fatalf("vhost:\n%s", conf)
	}
	n.start(t, addr)
	for i := range 2 {
		code, body := get(t, "http://"+addr+"/pool/b.deb")
		if code != 200 || body != "content of /pool/b.deb" {
			t.Fatalf("request %d: %d %q", i, code, body)
		}
	}
	if h := ff.hits.Load(); h != 1 {
		t.Fatalf("fetcher hits = %d, want 1", h)
	}
}
