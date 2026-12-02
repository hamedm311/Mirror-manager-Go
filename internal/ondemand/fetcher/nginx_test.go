package fetcher

import (
	"bytes"
	"crypto/rand"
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
	"testing"
	"time"
)

const nginxBin = "/usr/sbin/nginx"

// startNginx runs a private nginx (prefix, config, logs and pid in a temp
// dir, loopback high port) in front of fetcherURL with the ttl-0 vhost layout
// of the old config_gen. It is killed when the test ends.
func startNginx(t *testing.T, root, fetcherAddr string) string {
	t.Helper()
	if os.Getenv("MIRRORD_NO_NGINX") == "1" {
		t.Skip("MIRRORD_NO_NGINX=1")
	}
	if _, err := os.Stat(nginxBin); err != nil {
		t.Skip("nginx not installed")
	}
	dir := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	conf := fmt.Sprintf(`
events { worker_connections 64; }
http {
    access_log %[1]s/access.log;
    client_body_temp_path %[1]s/body;
    proxy_temp_path %[1]s/proxy;
    fastcgi_temp_path %[1]s/fastcgi;
    uwsgi_temp_path %[1]s/uwsgi;
    scgi_temp_path %[1]s/scgi;
    server {
        listen %[2]s;
        root %[3]s;
        autoindex off;
        location ~ \.od-tmp- { return 404; }
        location /__od-static/od/ { internal; alias %[3]s/; }
        location / { try_files $uri @miss; }
        location @miss {
            internal;
            proxy_pass http://%[4]s;
            proxy_set_header X-OD-Mirror od;
            proxy_http_version 1.1;
            proxy_buffering off;
            proxy_read_timeout 3600s;
        }
    }
}
`, dir, addr, root, fetcherAddr)
	cf := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(cf, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nginxBin, "-p", dir, "-c", cf, "-e", filepath.Join(dir, "error.log"),
		"-g", fmt.Sprintf("daemon off; master_process off; pid %s/nginx.pid;", dir))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start nginx: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
			return "http://" + addr
		}
		if time.Now().After(deadline) {
			el, _ := os.ReadFile(filepath.Join(dir, "error.log"))
			t.Fatalf("nginx did not start: %s %s", stderr.String(), el)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestBehindNginx(t *testing.T) {
	data := make([]byte, 200<<10)
	rand.Read(data)
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/base/pool/ü b+1.deb", "/base/range.bin":
			http.ServeContent(w, r, "", modTime, bytes.NewReader(data))
		default:
			http.NotFound(w, r)
		}
	})
	h := newHarness(t, o, nil)
	var fetcherHits atomic.Int64
	fs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetcherHits.Add(1)
		h.f.ServeHTTP(w, r)
	}))
	defer fs.Close()
	base := startNginx(t, h.root, strings.TrimPrefix(fs.URL, "http://"))

	get := func(path string, hdr map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	p := "/pool/" + EscapePath("ü b+1.deb")
	for i := range 2 {
		resp, body := get(p, nil)
		if resp.StatusCode != 200 || !bytes.Equal(body, data) {
			t.Fatalf("request %d: status %d, %d bytes", i, resp.StatusCode, len(body))
		}
	}
	if fetcherHits.Load() != 1 || o.hits.Load() != 1 {
		t.Fatalf("fetcher hits %d origin hits %d, want 1/1 (second request must be served by nginx alone)", fetcherHits.Load(), o.hits.Load())
	}

	// Range on a miss: the whole file is stored, nginx answers 206.
	resp, body := get("/range.bin", map[string]string{"Range": "bytes=10-19"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, data[10:20]) {
		t.Fatalf("range on miss: %d %q", resp.StatusCode, body)
	}
	if b, _ := os.ReadFile(filepath.Join(h.root, "range.bin")); !bytes.Equal(b, data) {
		t.Fatal("range miss did not store the full file")
	}

	// Errors pass through without files; temp names are never served.
	if resp, _ := get("/missing.deb", nil); resp.StatusCode != 404 {
		t.Fatalf("missing: %d", resp.StatusCode)
	}
	writeFile(t, filepath.Join(h.root, TempPrefix+"x.part"), "partial")
	if resp, _ := get("/"+TempPrefix+"x.part", nil); resp.StatusCode != 404 {
		t.Fatalf("temp file served: %d", resp.StatusCode)
	}
	if resp, _ := get("/__od-static/od/range.bin", nil); resp.StatusCode != 404 {
		t.Fatalf("internal location reachable: %d", resp.StatusCode)
	}
}
