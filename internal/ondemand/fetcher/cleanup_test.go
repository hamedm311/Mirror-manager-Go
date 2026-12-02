package fetcher

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hamedm311/Mirror-manager-Go/internal/config"
)

// stalefixture creates, under a fresh root, temp files of several ages, a
// normal file and a symlink to a directory outside the root that holds an
// old temp file (which must never be touched).
func staleFixture(t *testing.T) (root, outside string) {
	t.Helper()
	root, outside = t.TempDir(), t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	mk := func(p string, mt time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(root, TempPrefix+"old1"), old)
	mk(filepath.Join(root, "a/b", TempPrefix+"old2"), old)
	mk(filepath.Join(root, "a", TempPrefix+"fresh"), time.Now())
	mk(filepath.Join(root, "a/old-but-complete.iso"), old)
	mk(filepath.Join(outside, TempPrefix+"elsewhere"), old)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestCleanStaleTemp(t *testing.T) {
	root, outside := staleFixture(t)
	n, b, err := CleanStaleTemp(context.Background(), root, time.Hour, time.Now(), 1000)
	if err != nil || n != 2 || b != 2*int64(len("partial")) {
		t.Fatalf("removed %d files, %d bytes, err %v", n, b, err)
	}
	for p, want := range map[string]bool{
		filepath.Join(root, TempPrefix+"old1"):         false,
		filepath.Join(root, "a/b", TempPrefix+"old2"):  false,
		filepath.Join(root, "a", TempPrefix+"fresh"):   true,
		filepath.Join(root, "a/old-but-complete.iso"):  true,
		filepath.Join(outside, TempPrefix+"elsewhere"): true, // behind a symlink
		filepath.Join(root, "link"):                    true,
	} {
		if exists(p) != want {
			t.Errorf("%s exists = %v, want %v", p, !want, want)
		}
	}
	// Bounded walk: with a budget of 1 entry nothing below the root is seen.
	root2, _ := staleFixture(t)
	if n, _, err := CleanStaleTemp(context.Background(), root2, time.Hour, time.Now(), 1); err != nil || n != 0 {
		t.Errorf("bounded walk removed %d (err %v)", n, err)
	}
	if _, _, err := CleanStaleTemp(context.Background(), filepath.Join(root, "missing"), time.Hour, time.Now(), 10); err == nil {
		t.Error("missing root: no error")
	}
}

func TestNewCleansStaleTempInBackground(t *testing.T) {
	root, _ := staleFixture(t)
	od := config.OnDemand{ID: "od", Enabled: true, Origin: "https://origin.example.org", Root: root,
		MaxConcurrent: 1, MaxFileMB: 1, FetchConnections: 1}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	f, err := New([]config.OnDemand{od}, Options{Logger: quiet, RescanInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	f.Close() // waits for the cleanup
	if exists(filepath.Join(root, TempPrefix+"old1")) || !exists(filepath.Join(root, "a", TempPrefix+"fresh")) {
		t.Error("startup cleanup did not remove only the stale temp files")
	}

	root2, _ := staleFixture(t)
	od.Root = root2
	f, err = New([]config.OnDemand{od}, Options{Logger: quiet, RescanInterval: -1, TempMaxAge: -1})
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if !exists(filepath.Join(root2, TempPrefix+"old1")) {
		t.Error("TempMaxAge < 0 still cleaned")
	}
}
