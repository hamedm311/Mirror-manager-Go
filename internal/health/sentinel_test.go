package health

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var base = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// tree creates files (relative path → age in hours before base; < 0 means
// an empty file) and symlinks ("link -> target") below a temp root.
func tree(t *testing.T, files map[string]int) string {
	t.Helper()
	root := t.TempDir()
	for rel, age := range files {
		if l, target, ok := strings.Cut(rel, " -> "); ok {
			p := filepath.Join(root, l)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			continue
		}
		p := filepath.Join(root, rel)
		if strings.HasSuffix(rel, "/") {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte("x")
		if age < 0 {
			content = nil
			age = 0
		}
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(-time.Duration(age) * time.Hour)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestFindSentinel(t *testing.T) {
	tests := []struct {
		name       string
		kind       string
		configured string
		files      map[string]int
		want       string // "" = ErrNoSentinel
	}{
		{"apt newest suite", "apt", "", map[string]int{
			"dists/bookworm/InRelease": 5, "dists/bookworm/Release": 5, "dists/trixie/InRelease": 1,
			"dists/trixie/main/binary-amd64/Release": 0, // per-component Release is not a sentinel
			"pool/main/InRelease":                    0, "Release": 0,
		}, "dists/trixie/InRelease"},
		{"apt nested repo (mariadb)", "apt", "", map[string]int{
			"repo/11.8/ubuntu/dists/noble/InRelease": 2, "repo/11.8/debian/dists/bookworm/InRelease": 3,
		}, "repo/11.8/ubuntu/dists/noble/InRelease"},
		{"apt ignores empty files", "apt", "", map[string]int{
			"dists/a/InRelease": -1, "dists/b/Release": 9,
		}, "dists/b/Release"},
		{"yum newest repomd", "yum", "", map[string]int{
			"9.4/BaseOS/x86_64/os/repodata/repomd.xml": 4, "9.4/AppStream/x86_64/os/repodata/repomd.xml": 2,
			"9.4/BaseOS/x86_64/os/Packages/repodata/repomd.xml": 0, // pruned
		}, "9.4/AppStream/x86_64/os/repodata/repomd.xml"},
		{"yum too deep", "yum", "", map[string]int{"a/b/c/d/e/repodata/repomd.xml": 1}, ""},
		{"pacman db through symlink", "pacman", "", map[string]int{
			"core/os/x86_64/core.db.tar.gz": 3, "core/os/x86_64/core.db -> core.db.tar.gz": 0,
			"extra/os/x86_64/extra.db.tar.gz": 1, "extra/os/x86_64/extra.db -> extra.db.tar.gz": 0,
			"pool/packages/x.db": 0,
		}, "extra/os/x86_64/extra.db"},
		{"bsd checksum", "bsd", "", map[string]int{
			"releases/ISO-IMAGES/14.1/CHECKSUM.SHA256-FreeBSD-14.1-RELEASE-amd64": 10, "TIMESTAMP": 2,
		}, "TIMESTAMP"},
		{"gentoo portage", "gentoo", "", map[string]int{
			"metadata/timestamp.chk": 1, "app-misc/foo/timestamp.chk": 0,
		}, "metadata/timestamp.chk"},
		{"gentoo distfiles", "gentoo", "", map[string]int{"timestamp.x": 1, "distfiles/timestamp.x": 0}, "timestamp.x"},
		{"iso checksums", "iso", "", map[string]int{
			"12.8.0/amd64/iso-cd/SHA256SUMS": 3, "12.8.0/amd64/iso-dvd/SHA512SUMS": 2, "CHECKSUM": 9,
		}, "12.8.0/amd64/iso-dvd/SHA512SUMS"},
		{"generic configured", "generic", "project/trace/master", map[string]int{"project/trace/master": 1}, "project/trace/master"},
		{"configured wins over kind", "apt", "TIME", map[string]int{"TIME": 9, "dists/a/InRelease": 1}, "TIME"},
		{"nothing", "apt", "", map[string]int{"README": 1}, ""},
		{"hidden dirs skipped", "apt", "", map[string]int{".~tmp~/dists/a/InRelease": 1}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := tree(t, tc.files)
			s, _, err := FindSentinel(context.Background(), root, tc.kind, tc.configured, WalkOptions{})
			if tc.want == "" {
				if !errors.Is(err, ErrNoSentinel) {
					t.Fatalf("got %+v, %v; want ErrNoSentinel", s, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.Rel != tc.want {
				t.Errorf("sentinel = %s, want %s", s.Rel, tc.want)
			}
			if s.Mtime.IsZero() {
				t.Error("zero mtime")
			}
		})
	}
}

func TestFindSentinelErrors(t *testing.T) {
	root := tree(t, map[string]int{"dir/": 0})
	tests := []struct {
		name, kind, configured, root string
	}{
		{"configured missing", "generic", "nope", root},
		{"configured is a dir", "generic", "dir", root},
		{"configured escapes", "generic", "../x", root},
		{"generic without sentinel", "generic", "", root},
		{"missing root", "apt", "", filepath.Join(root, "absent")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := FindSentinel(context.Background(), tc.root, tc.kind, tc.configured, WalkOptions{}); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

func TestFindSentinelBounded(t *testing.T) {
	files := map[string]int{"dists/a/InRelease": 1}
	for i := range 300 {
		files[fmt.Sprintf("zz/d%03d/", i)] = 0
	}
	root := tree(t, files)
	// A symlink loop must not be followed.
	if err := os.Symlink(".", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}

	t.Run("entry cap", func(t *testing.T) {
		_, st, _ := FindSentinel(context.Background(), root, "apt", "", WalkOptions{MaxEntries: 50})
		if st.Truncated == "" || st.Entries > 50+readChunk {
			t.Errorf("stats = %+v", st)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, st, err := FindSentinel(ctx, root, "apt", "", WalkOptions{})
		if st.Truncated == "" || !errors.Is(err, ErrNoSentinel) {
			t.Errorf("stats = %+v err = %v", st, err)
		}
	})
	t.Run("depth override", func(t *testing.T) {
		_, _, err := FindSentinel(context.Background(), root, "apt", "", WalkOptions{MaxDepth: 1})
		if !errors.Is(err, ErrNoSentinel) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("full", func(t *testing.T) {
		s, st, err := FindSentinel(context.Background(), root, "apt", "", WalkOptions{})
		if err != nil || s.Rel != "dists/a/InRelease" || st.Truncated != "" {
			t.Errorf("s = %+v st = %+v err = %v", s, st, err)
		}
	})
}

// generic without a configured sentinel searches the old system's fallback
// file set (alpine, mxlinux and other layouts without a known kind).
func TestFindSentinelGenericFallback(t *testing.T) {
	root := tree(t, map[string]int{
		"last-updated":                        5,
		"edge/main/x86_64/APKINDEX.tar.gz":    1,
		"v3.20/releases/x86_64/sha256sum.txt": 2,
		"README":                              0,
	})
	s, _, err := FindSentinel(context.Background(), root, "generic", "", WalkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Rel != "v3.20/releases/x86_64/sha256sum.txt" {
		t.Errorf("sentinel = %q, want the newest fallback file", s.Rel)
	}
}
