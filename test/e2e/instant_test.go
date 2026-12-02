package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/agent"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand"
	"github.com/hamedm311/Mirror-manager-Go/internal/ondemand/fetcher"
	"github.com/hamedm311/Mirror-manager-Go/internal/store"
)

const nginxBin = "/usr/sbin/nginx"

// requireTools skips the test when the external programs are unavailable.
func requireTools(t *testing.T) string {
	t.Helper()
	if os.Getenv("MIRRORD_NO_NGINX") == "1" {
		t.Skip("MIRRORD_NO_NGINX=1")
	}
	if _, err := os.Stat(nginxBin); err != nil {
		t.Skip("nginx not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("e2e tests never run as root")
	}
	if testing.Short() {
		t.Skip("builds the binary; skipped with -short")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not on PATH")
	}
	return goBin
}

// buildMirrord builds cmd/mirrord once into dir and returns its path.
func buildMirrord(t *testing.T, goBin, dir string) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "mirrord")
	cmd := exec.Command(goBin, "build", "-o", out, "./cmd/mirrord")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return out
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

func waitListening(t *testing.T, what, addr string, timeout time.Duration, diag func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not listen on %s: %s", what, addr, diag())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockedBuffer collects a child's stderr for failure messages.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startProcess starts cmd in its own process group and kills the group when
// the test ends.
func startProcess(t *testing.T, cmd *exec.Cmd) *lockedBuffer {
	t.Helper()
	var errb lockedBuffer
	cmd.Stdout, cmd.Stderr = &errb, &errb
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", cmd.Path, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return &errb
}

// origin is an https origin that counts the requests for each path.
type origin struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits map[string]int
	body []byte
	mod  time.Time
}

func newOrigin(t *testing.T, body []byte) *origin {
	o := &origin{hits: map[string]int{}, body: body, mod: time.Now().Add(-time.Hour).UTC().Truncate(time.Second)}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.hits[r.Method+" "+r.URL.Path]++
		o.mu.Unlock()
		if r.URL.Path != "/base/pool/main/a.deb" {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "a.deb", o.mod, bytes.NewReader(o.body))
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *origin) total() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, v := range o.hits {
		n += v
	}
	return n
}

// TestInstantMirrorEndToEnd: real fetcher binary + private nginx with the
// agent-generated vhost + https origin. The first request is a miss served
// via the fetcher (file stored on disk), the second a hit served by nginx
// alone with no new origin request; the agent's stats loop then counts one
// miss and one hit from the access log and one fetch from the event log.
func TestInstantMirrorEndToEnd(t *testing.T) {
	goBin := requireTools(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := func(s string) string { return filepath.Join(tmp, s) }
	for _, d := range []string{"bin", "etc", "state", "run", "www", "vol/od1", "nginx/conf.d", "nginx/logs", "od-logs", "acme"} {
		if err := os.MkdirAll(p(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := buildMirrord(t, goBin, p("bin"))

	body := bytes.Repeat([]byte("mirrord e2e payload\n"), 4096) // 80 KiB, below parallel_min_mb
	org := newOrigin(t, body)
	originURL := org.srv.URL + "/base"

	fetcherAddr, nginxAddr, readyAddr := freeAddr(t), freeAddr(t), freeAddr(t)
	const domain = "od1.e2e.test"
	writeFile(t, p("etc/mirrord.yaml"), fmt.Sprintf(`state_dir: %[1]s/state
run_dir: %[1]s/run
webroot: %[1]s/www
timezone: UTC
nginx_bin: %[2]s
volumes:
  - id: v1
    mount: %[1]s/vol
nginx:
  conf_dir: %[1]s/nginx/conf.d
  log_dir: %[1]s/od-logs
  fetcher_addr: %[3]s
  proxy_read_timeout: 60s
`, tmp, nginxBin, fetcherAddr))
	writeFile(t, p("etc/mirrors.yaml"), "mirrors: []\n")
	writeFile(t, p("etc/ondemand.yaml"), fmt.Sprintf(`mirrors:
  - id: od1
    domain: %s
    enabled: true
    origin: %s
    root: %s/vol/od1
    ttl: 0s
    allow_private_origin: true
    insecure_tls: true
    tls: {mode: none}
`, domain, originURL, tmp))

	// check-config of the e2e config through the binary.
	if out, err := exec.Command(bin, "check-config", "-dir", p("etc")).CombinedOutput(); err != nil {
		t.Fatalf("check-config: %v\n%s", err, out)
	}

	// Private nginx: temp prefix, includes the agent's conf dir; a probe
	// server on readyAddr tells when the master is up.
	nconf := p("nginx/nginx.conf")
	writeFile(t, nconf, fmt.Sprintf(`pid %[1]s/nginx.pid;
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
    server { listen %[3]s; return 204; }
    include %[2]s/*.conf;
}
`, p("nginx"), p("nginx/conf.d"), readyAddr))
	nginxArgs := []string{"-p", p("nginx"), "-c", nconf, "-e", p("nginx/error.log")}
	nlog := startProcess(t, exec.Command(nginxBin, append(nginxArgs, "-g", "daemon off;")...))
	nginxDiag := func() string {
		el, _ := os.ReadFile(p("nginx/error.log"))
		return nlog.String() + string(el)
	}
	waitListening(t, "nginx", readyAddr, 5*time.Second, nginxDiag)

	// Fetcher: the real binary, not root, admin endpoint disabled; the
	// temp "volume" is not a mount, so the mount check is off.
	flog := startProcess(t, exec.Command(bin, "fetcher", "-config-dir", p("etc"), "-state-dir", p("state"), "-addr", fetcherAddr, "-admin-addr", "", "-no-mount-check"))
	waitListening(t, "fetcher", fetcherAddr, 10*time.Second, flog.String)

	// Agent in-process: generates the vhost, runs nginx -t and -s reload on
	// the private nginx, and ingests statistics.
	a, err := agent.New(agent.Options{
		ConfigDir:         p("etc"),
		SocketPath:        "-",
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		Tick:              time.Hour,
		HealthStartDelay:  time.Hour,
		VolumeStartDelay:  time.Hour,
		CacheScanInterval: time.Hour,
		StatsInterval:     200 * time.Millisecond,
		NginxArgs:         nginxArgs,
		NginxConf: ondemand.ConfOptions{ListenHTTP: nginxAddr, AcmeRoot: p("acme"),
			CertExists: func(string) bool { return false }},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("agent run: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("agent did not stop")
		}
		_ = a.Close()
	})
	waitListening(t, "generated instant-mirror vhost", nginxAddr, 15*time.Second, func() string {
		vh, _ := os.ReadFile(filepath.Join(p("nginx/conf.d"), ondemand.ConfName("od1")))
		return nginxDiag() + "\nvhost:\n" + string(vh)
	})
	vhost, err := os.ReadFile(filepath.Join(p("nginx/conf.d"), ondemand.ConfName("od1")))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"proxy_set_header " + fetcher.MirrorHeader + " od1;",
		"location " + fetcher.StaticPrefix + "od1/ {",
		"proxy_pass http://" + fetcherAddr + ";",
		"try_files $uri @miss;",
	} {
		if !bytes.Contains(vhost, []byte(want)) {
			t.Errorf("vhost lacks %q:\n%s", want, vhost)
		}
	}

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(path string) (int, []byte, http.Header) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+nginxAddr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = domain
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, b, resp.Header
	}
	want := sha256.Sum256(body)

	// 1st request: miss → fetcher → origin → stored → X-Accel-Redirect.
	code, got, hdr := get("/pool/main/a.deb")
	if code != http.StatusOK || sha256.Sum256(got) != want {
		t.Fatalf("first request: %d, %d bytes\nfetcher: %s\nnginx: %s", code, len(got), flog.String(), nginxDiag())
	}
	if hdr.Get("X-Accel-Redirect") != "" {
		t.Errorf("internal X-Accel-Redirect leaked to the client: %q", hdr.Get("X-Accel-Redirect"))
	}
	if n := org.total(); n != 1 {
		t.Fatalf("origin requests after miss = %d, want 1 (%v)", n, org.hits)
	}
	stored, err := os.ReadFile(p("vol/od1/pool/main/a.deb"))
	if err != nil || sha256.Sum256(stored) != want {
		t.Fatalf("stored file: %v (%d bytes)", err, len(stored))
	}
	if left, _ := filepath.Glob(p("vol/od1/pool/main/" + fetcher.TempPrefix + "*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}

	// 2nd request: hit served by nginx from disk; the origin is not asked.
	code, got, _ = get("/pool/main/a.deb")
	if code != http.StatusOK || sha256.Sum256(got) != want {
		t.Fatalf("second request: %d, %d bytes", code, len(got))
	}
	if n := org.total(); n != 1 {
		t.Fatalf("origin requests after hit = %d, want still 1 (%v)", n, org.hits)
	}

	// Access log: the miss has the fetcher as upstream, the hit has none.
	accessLog := ondemand.AccessLogPath(p("od-logs"), "od1")
	var recs []ondemand.AccessRecord
	var raw []string
	waitFor(t, "two access log lines", 5*time.Second, func() bool {
		recs, raw = readAccess(t, accessLog)
		return len(recs) >= 2
	})
	if len(recs) != 2 || recs[0].Hit || !recs[1].Hit {
		t.Fatalf("access log hit/miss = %+v\n%s", recs, strings.Join(raw, "\n"))
	}
	if !strings.Contains(raw[0], `ua="`+fetcherAddr+`"`) || !strings.Contains(raw[1], `ua="-"`) {
		t.Errorf("access log upstream fields:\n%s", strings.Join(raw, "\n"))
	}
	for i, r := range recs {
		if r.Status != http.StatusOK || r.Bytes != int64(len(body)) {
			t.Errorf("access line %d: status %d bytes %d", i, r.Status, r.Bytes)
		}
	}

	// Fetcher event log: one successful fetch of the whole file.
	events, err := os.ReadFile(ondemand.EventsLogPath(p("state")))
	if err != nil || !bytes.Contains(events, []byte(`"kind":"`+fetcher.KindFetchOK+`"`)) {
		t.Fatalf("event log: %v\n%s", err, events)
	}

	// Agent stats ingest (its own loop): 1 miss, 1 hit, 1 fetch.
	st, err := store.Open(filepath.Join(p("state"), agent.DBFileName), true)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var sum store.OndemandStats
	waitFor(t, "agent stats ingest", 10*time.Second, func() bool {
		rows, err := st.ListOndemandStats(context.Background(), "od1", 0)
		if err != nil {
			t.Fatal(err)
		}
		sum = store.OndemandStats{}
		for _, r := range rows {
			sum.Hits += r.Hits
			sum.Misses += r.Misses
			sum.BytesServed += r.BytesServed
			sum.FetchOK += r.FetchOK
			sum.FetchBytes += r.FetchBytes
		}
		return sum.Hits+sum.Misses >= 2 && sum.FetchOK >= 1
	})
	if sum.Hits != 1 || sum.Misses != 1 || sum.FetchOK != 1 ||
		sum.BytesServed != 2*int64(len(body)) || sum.FetchBytes != int64(len(body)) {
		t.Fatalf("ondemand stats = %+v", sum)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// readAccess parses every complete od_hitmiss line of path.
func readAccess(t *testing.T, path string) ([]ondemand.AccessRecord, []string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	var recs []ondemand.AccessRecord
	var raw []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		r, ok := ondemand.ParseAccessLine(sc.Bytes())
		if !ok {
			t.Fatalf("unparsable access log line: %q", sc.Text())
		}
		recs = append(recs, r)
		raw = append(raw, sc.Text())
	}
	return recs, raw
}
