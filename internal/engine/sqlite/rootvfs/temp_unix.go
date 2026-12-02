//go:build linux || darwin

package rootvfs

import (
	"os"

	lib "modernc.org/sqlite/lib"
)

// openTemp serves a temporary file: SQLite passed no name. The file is
// created in os.TempDir() under a name qh chooses and unlinked at once, so it
// never touches the workspace directory and nothing is left after close.
func (g *Gen) openTemp(flags int32) (*file, int32) {
	f, err := os.CreateTemp(os.TempDir(), "qhsqlite-*")
	if err != nil {
		return nil, lib.SQLITE_CANTOPEN
	}
	os.Remove(f.Name())
	fd, err := fdOf(f)
	if err != nil {
		f.Close()
		return nil, lib.SQLITE_CANTOPEN
	}
	return &file{g: g, h: osHandle{fd: fd, f: f}, typ: flags & typeMask, ctrl: ctrlPSOW}, lib.SQLITE_OK
}
