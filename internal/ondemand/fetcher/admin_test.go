package fetcher

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

const testSecret = "0123456789abcdef-secret"

func adminServer(t *testing.T, h *harness) *AdminClient {
	t.Helper()
	srv := httptest.NewServer(h.f.AdminHandler([]byte(testSecret)))
	t.Cleanup(srv.Close)
	return &AdminClient{Addr: strings.TrimPrefix(srv.URL, "http://"), Secret: []byte(testSecret)}
}

func TestPurgePath(t *testing.T) {
	o := newOrigin(t, files(map[string]string{"/base/dir/a.deb": "AAAA"}, modTime))
	h := newHarness(t, o, func(od *config.OnDemand, _ *Options) { od.MaxCacheMB = 10 })
	c := adminServer(t, h)
	wantAccel(t, h.do(http.MethodGet, "/dir/a.deb"), "/__od-static/od/dir/a.deb")
	if h.f.CacheBytes("od") != 4 {
		t.Fatalf("usage %d", h.f.CacheBytes("od"))
	}
	res, err := c.Purge(t.Context(), "od", "dir/a.deb")
	if err != nil {
		t.Fatal(err)
	}
	if res != (PurgeResult{Mirror: "od", Path: "dir/a.deb", RemovedFiles: 1, RemovedBytes: 4}) {
		t.Fatalf("result %+v", res)
	}
	if _, err := os.Stat(filepath.Join(h.root, "dir/a.deb")); err == nil {
		t.Fatal("file still there")
	}
	if h.f.CacheBytes("od") != 0 {
		t.Fatalf("usage %d after purge", h.f.CacheBytes("od"))
	}
	// Not cached any more: purge again removes nothing; next GET re-fetches once.
	if res, err = c.Purge(t.Context(), "od", "dir/a.deb"); err != nil || res.RemovedFiles != 0 {
		t.Fatalf("second purge %+v %v", res, err)
	}
	wantAccel(t, h.do(http.MethodGet, "/dir/a.deb"), "/__od-static/od/dir/a.deb")
	if o.hits.Load() != 2 {
		t.Fatalf("origin hits %d, want 2", o.hits.Load())
	}

	for _, bad := range []string{"../x", "/abs", "a//b", ".od-tmp-1.part", "a\nb"} {
		if _, err := c.Purge(t.Context(), "od", bad); err == nil || !strings.Contains(err.Error(), "400") {
			t.Errorf("purge %q: %v, want 400", bad, err)
		}
	}
	if _, err := c.Purge(t.Context(), "nope", ""); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("unknown mirror: %v", err)
	}
}

func TestPurgePathWaitsForFetch(t *testing.T) {
	gate := make(chan struct{})
	o := newOrigin(t, func(w http.ResponseWriter, r *http.Request) {
		<-gate
		io.WriteString(w, "data")
	})
	h := newHarness(t, o, nil)
	done := make(chan struct{})
	go func() {
		h.do(http.MethodGet, "/f")
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := h.f.Purge(ctx, "od", "f"); err == nil {
		t.Fatal("purge did not wait for the in-flight fetch")
	}
	close(gate)
	<-done
	res, err := h.f.Purge(t.Context(), "od", "f")
	if err != nil || res.RemovedFiles != 1 {
		t.Fatalf("purge after fetch: %+v %v", res, err)
	}
}

func TestPurgeAll(t *testing.T) {
	h := newHarness(t, nil, func(od *config.OnDemand, _ *Options) { od.MaxCacheMB = 10 })
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "keep.txt"), "outside")
	writeFile(t, filepath.Join(h.root, "a.deb"), "12345")
	writeFile(t, filepath.Join(h.root, "x/y/b.rpm"), "123")
	writeFile(t, filepath.Join(h.root, "x/"+TempPrefix+"abc.part"), "in-progress")
	if err := os.Symlink(outside, filepath.Join(h.root, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "keep.txt"), filepath.Join(h.root, "filelink")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.root, "empty/dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Rescan so the counter knows about the preloaded files (5+3 bytes).
	h.f.mirror("od").usage.scanned = false
	if err := h.f.Reload([]config.OnDemand{h.f.mirror("od").cfg}); err != nil {
		t.Fatal(err)
	}
	if h.f.CacheBytes("od") != 8 {
		t.Fatalf("usage %d, want 8", h.f.CacheBytes("od"))
	}
	h.f.neg.put(negKey("od", "gone"), 404)
	h.f.neg.put(negKey("other", "gone"), 404)

	c := adminServer(t, h)
	res, err := c.Purge(t.Context(), "od", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.RemovedFiles != 2 || res.RemovedBytes != 8 {
		t.Fatalf("result %+v", res)
	}
	if h.f.CacheBytes("od") != 0 {
		t.Fatalf("usage %d after purge-all", h.f.CacheBytes("od"))
	}
	for _, keep := range []string{"x/" + TempPrefix + "abc.part", "dirlink", "filelink"} {
		if _, err := os.Lstat(filepath.Join(h.root, keep)); err != nil {
			t.Errorf("%s removed: %v", keep, err)
		}
	}
	for _, gone := range []string{"a.deb", "x/y", "empty"} {
		if _, err := os.Lstat(filepath.Join(h.root, gone)); err == nil {
			t.Errorf("%s still present", gone)
		}
	}
	if b, err := os.ReadFile(filepath.Join(outside, "keep.txt")); err != nil || string(b) != "outside" {
		t.Fatal("file outside the root touched")
	}
	if _, ok := h.f.neg.get(negKey("od", "gone")); ok {
		t.Error("negative cache of the mirror not cleared")
	}
	if _, ok := h.f.neg.get(negKey("other", "gone")); !ok {
		t.Error("negative cache of another mirror cleared")
	}
}

func TestAdminAuth(t *testing.T) {
	h := newHarness(t, nil, nil)
	srv := httptest.NewServer(h.f.AdminHandler([]byte(testSecret)))
	defer srv.Close()
	tests := []struct {
		name, method, path, auth, body string
		code                           int
	}{
		{"no auth", "POST", PurgePath, "", `{"mirror":"od","path":""}`, 401},
		{"wrong secret", "POST", PurgePath, "Bearer nope", `{"mirror":"od","path":""}`, 401},
		{"secret prefix", "POST", PurgePath, "Bearer " + testSecret[:10], `{"mirror":"od","path":""}`, 401},
		{"get", "GET", PurgePath, "Bearer " + testSecret, "", 405},
		{"other path", "POST", "/admin/x", "Bearer " + testSecret, "{}", 404},
		{"unknown field", "POST", PurgePath, "Bearer " + testSecret, `{"mirror":"od","rm":"-rf"}`, 400},
		{"bad json", "POST", PurgePath, "Bearer " + testSecret, `{`, 400},
		{"ok", "POST", PurgePath, "Bearer " + testSecret, `{"mirror":"od","path":""}`, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader(tc.body))
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.code {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.code)
			}
		})
	}
}

func TestReadSecretFile(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name    string
		content string
		mode    os.FileMode
		ok      bool
	}{
		{"good", testSecret + "\n", 0o600, true},
		{"owner read only", testSecret, 0o400, true},
		{"group readable", testSecret, 0o640, false},
		{"world readable", testSecret, 0o604, false},
		{"too short", "short\n", 0o600, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name)
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, tc.mode); err != nil {
				t.Fatal(err)
			}
			got, err := ReadSecretFile(p)
			if tc.ok != (err == nil) {
				t.Fatalf("err %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && string(got) != testSecret {
				t.Fatalf("secret %q", got)
			}
		})
	}
	if _, err := ReadSecretFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
	link := filepath.Join(dir, "link")
	_ = os.Symlink(filepath.Join(dir, "good"), link)
	if _, err := ReadSecretFile(link); err == nil {
		t.Fatal("symlink accepted")
	}
}
