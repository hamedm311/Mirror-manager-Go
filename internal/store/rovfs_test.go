package store

import (
	"os"
	"path/filepath"
	"testing"
)

// The panel reads the agent's live WAL database as another user: it may read
// mirrord.db, -wal and -shm (0640, group mirrord-panel) but write none of them
// and cannot create files in the state directory (ProtectSystem=strict).
// Production v0.1.2 failed here with "unable to open database file".
func TestReadOnlyOpenOfLiveWALWithoutWriteAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "mirrord.db")
	w, err := Open(p, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.EnsureMirrorState(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"", "-wal", "-shm"} {
		if err := os.Chmod(p+s, 0o440); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o550); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(dir, 0o750)
		for _, s := range []string{"", "-wal", "-shm"} {
			os.Chmod(p+s, 0o640)
		}
	})

	r, err := Open(p, true)
	if err != nil {
		t.Fatalf("read-only open of a live WAL db without write access: %v", err)
	}
	defer r.Close()
	if _, err := r.GetMirrorState(ctx, "a"); err != nil {
		t.Fatalf("read: %v", err)
	}
	// The reader sees the agent's later commits.
	if err := w.SetPaused(ctx, "a", true); err != nil {
		t.Fatal(err)
	}
	m, err := r.GetMirrorState(ctx, "a")
	if err != nil || !m.Paused {
		t.Fatalf("after agent write: %+v %v", m, err)
	}
	// And it still cannot write.
	if err := r.SetPaused(ctx, "a", false); err == nil {
		t.Fatal("read-only store wrote")
	}
}
