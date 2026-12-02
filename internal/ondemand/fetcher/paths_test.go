package fetcher

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafeTarget(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(root, "dir", "f.deb"), "x")
	writeFile(t, filepath.Join(root, "plainfile"), "x")
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "dir"), filepath.Join(root, "inlink")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, rel string
		ok        bool
	}{
		{"simple", "a.deb", true},
		{"nested missing", "x/y/z.rpm", true},
		{"nested existing", "dir/f.deb", true},
		{"non-ascii", "پکیج/فایل ۱.deb", true},
		{"space inside", "a b.deb", true},
		{"empty", "", false},
		{"leading slash", "/etc/passwd", false},
		{"trailing slash", "dir/", false},
		{"double slash", "a//b", false},
		{"dot", "./a", false},
		{"dotdot", "../etc/passwd", false},
		{"dotdot middle", "a/../../b", false},
		{"dotdot end", "a/..", false},
		{"nul", "a\x00b", false},
		{"newline", "a\nb", false},
		{"tab", "a\tb", false},
		{"del", "a\x7fb", false},
		{"c1 control", "a\u0085b", false},
		{"leading space", " a", false},
		{"trailing space", "a ", false},
		{"invalid utf8", "a\xffb", false},
		{"temp prefix", ".od-tmp-123.part", false},
		{"temp prefix nested", "dir/.od-tmp-x", false},
		{"long segment", strings.Repeat("a", 256), false},
		{"max segment", strings.Repeat("a", 255), true},
		{"too long", strings.Repeat("a/", 512) + "b", false},
		{"symlink intermediate (outside)", "link/x", false},
		{"symlink intermediate (inside)", "inlink/f.deb", false},
		{"file as directory", "plainfile/x", false},
		{"final symlink name allowed lexically", "link", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SafeTarget(root, tc.rel)
			if tc.ok {
				if err != nil {
					t.Fatalf("SafeTarget(%q) = %v, want ok", tc.rel, err)
				}
				rr, _ := filepath.EvalSymlinks(root)
				if got != filepath.Join(rr, tc.rel) {
					t.Fatalf("SafeTarget(%q) = %q", tc.rel, got)
				}
				return
			}
			if err == nil {
				t.Fatalf("SafeTarget(%q) = %q, want error", tc.rel, got)
			}
			if !errors.Is(err, ErrInvalidPath) {
				t.Fatalf("error %v does not wrap ErrInvalidPath", err)
			}
		})
	}
}

func TestSafeTargetSymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got, err := SafeTarget(link, "a/b")
	if err != nil {
		t.Fatal(err)
	}
	rr, _ := filepath.EvalSymlinks(real)
	if got != filepath.Join(rr, "a/b") {
		t.Fatalf("got %q", got)
	}
	if _, err := SafeTarget(filepath.Join(t.TempDir(), "missing"), "a"); err == nil {
		t.Fatal("missing root accepted")
	}
}

func TestRequestRel(t *testing.T) {
	tests := map[string]string{
		"/a/b":       "a/b",
		"//a//b///c": "a/b/c",
		"/":          "",
		"/a/":        "a/",
		"a":          "a",
	}
	for in, want := range tests {
		if got := requestRel(in); got != want {
			t.Errorf("requestRel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEscapeAndAccel(t *testing.T) {
	tests := []struct{ rel, esc string }{
		{"a/b.deb", "a/b.deb"},
		{"a b/c?d#e%f.deb", "a%20b/c%3Fd%23e%25f.deb"},
		{"پ/ü.rpm", "%D9%BE/%C3%BC.rpm"},
		{"pool/libc++_1.0+dfsg.deb", "pool/libc++_1.0+dfsg.deb"},
	}
	for _, tc := range tests {
		if got := EscapePath(tc.rel); got != tc.esc {
			t.Errorf("EscapePath(%q) = %q, want %q", tc.rel, got, tc.esc)
		}
		if got := AccelPath("my-od", tc.rel); got != "/__od-static/my-od/"+tc.esc {
			t.Errorf("AccelPath = %q", got)
		}
	}
}
