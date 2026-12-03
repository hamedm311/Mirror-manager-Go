package store

import (
	"errors"
	"io/fs"

	"github.com/ncruces/go-sqlite3/vfs"
)

// roVFSName is the VFS the panel's read-only connections use.
const roVFSName = "mirrord-ro"

// roVFS wraps the "os" VFS with the fallback SQLite's own unix VFS has and
// ncruces' does not: when the main database or its -wal cannot be opened
// read-write because of permissions, open it read-only instead and tell
// SQLite so. The panel runs as a user that may read the agent's 0640
// mirrord.db, -wal and -shm (group mirrord-panel) but never write them; a
// WAL reader needs exactly that (the -shm already falls back to read-only
// mapping in the os VFS).
type roVFS struct{ vfs.VFSFilename }

func (v roVFS) OpenFilename(name *vfs.Filename, flags vfs.OpenFlag) (vfs.File, vfs.OpenFlag, error) {
	f, out, err := v.VFSFilename.OpenFilename(name, flags)
	if err != nil && name != nil && errors.Is(err, fs.ErrPermission) &&
		flags&vfs.OPEN_READWRITE != 0 && flags&(vfs.OPEN_MAIN_DB|vfs.OPEN_WAL) != 0 {
		ro := flags&^(vfs.OPEN_READWRITE|vfs.OPEN_CREATE) | vfs.OPEN_READONLY
		return v.VFSFilename.OpenFilename(name, ro)
	}
	return f, out, err
}

func init() {
	base, ok := vfs.Find("os").(vfs.VFSFilename)
	if !ok {
		panic("store: the os VFS does not support filenames")
	}
	vfs.Register(roVFSName, roVFS{base})
}
