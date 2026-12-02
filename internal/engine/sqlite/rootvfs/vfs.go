//go:build linux || darwin || windows

package rootvfs

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"

	lib "modernc.org/sqlite/lib"
)

// This file holds the VFS path methods' rules, which are the same on every
// platform: which names a generation accepts, and what it answers for names
// outside the workspace directory. The platform files do the file system
// work through the generation's root.

// typeMask selects the file type from xOpen's flags, as native SQLite does.
const typeMask = 0x0FFF00

// maxMains bounds the set of main-file names a generation accepts.
const maxMains = 64

// openTrace, when set, sees the root-relative name ("" for a temporary file)
// and the flags of every xOpen this package serves. Tests only.
var openTrace atomic.Pointer[func(rel string, flags int32)]

// xFullPathname maps name, an absolute name from SQLite, to the logical name
// of the file it reaches inside the workspace directory. A name outside it
// returns SQLITE_AUTH and any other failure SQLITE_CANTOPEN. A followed link
// returns SQLITE_OK_SYMLINK, as natively, including a link above the
// workspace directory when name is spelled through it.
//
// The result for the configured database path becomes a main-file name that
// xOpen accepts.
func (g *Gen) xFullPathname(name string) (string, int32) {
	out, linked, err := g.m.fullPathname(g.root, name)
	switch {
	case errors.Is(err, errOutside):
		return "", lib.SQLITE_AUTH
	case err != nil:
		return "", lib.SQLITE_CANTOPEN
	}
	if g.mainRel != "" {
		if rel, ok := g.m.rel(name); ok && rel == g.mainRel {
			g.acceptMain(out)
		}
	}
	if linked || g.viaLink(name) {
		return out, lib.SQLITE_OK_SYMLINK
	}
	return out, lib.SQLITE_OK
}

// viaLink reports whether name reaches the workspace directory through a
// symlink above it: it is spelled under the configured directory, which
// differs from its resolved prefix.
func (g *Gen) viaLink(name string) bool {
	if g.m.prefix == g.m.fileRoot {
		return false
	}
	clean := filepath.Clean(name)
	_, underPrefix := under(clean, g.m.prefix)
	_, underRoot := under(clean, g.m.fileRoot)
	return underRoot && !underPrefix
}

// acceptMain adds name to the main-file names that xOpen accepts. The set
// holds at most maxMains names; the oldest is dropped first, and is refused
// if SQLite opens it later.
func (g *Gen) acceptMain(name string) {
	g.mainsMu.Lock()
	defer g.mainsMu.Unlock()
	if _, ok := g.mains[name]; ok {
		return
	}
	if g.mains == nil {
		g.mains = map[string]struct{}{}
	}
	if len(g.mainOrder) == maxMains {
		delete(g.mains, g.mainOrder[0])
		g.mainOrder = g.mainOrder[1:]
	}
	g.mains[name] = struct{}{}
	g.mainOrder = append(g.mainOrder, name)
}

// isMain reports whether name is a main-file name this generation accepts.
func (g *Gen) isMain(name string) bool {
	g.mainsMu.Lock()
	defer g.mainsMu.Unlock()
	_, ok := g.mains[name]
	return ok
}

// isSidecar reports whether name is an accepted main-file name followed by
// suffix.
func (g *Gen) isSidecar(name, suffix string) bool {
	main, ok := strings.CutSuffix(name, suffix)
	return ok && g.isMain(main)
}

// xOpen opens a file for SQLite. temp means SQLite passed no name: the file
// is a temporary file in os.TempDir(). It returns the open file, the flags it
// was opened with (SQLite's pOutFlags) and the result code.
//
// Names outside the workspace directory, main files other than this
// generation's database and sidecars of any other file return SQLITE_AUTH.
// Files that are not regular files with a single link return SQLITE_PERM.
func (g *Gen) xOpen(name string, temp bool, flags int32) (*file, int32, int32) {
	if temp {
		if t := openTrace.Load(); t != nil {
			(*t)("", flags)
		}
		f, rc := g.openTemp(flags)
		return f, flags, rc
	}
	rel, ok := g.m.rel(name)
	if !ok {
		return nil, 0, lib.SQLITE_AUTH
	}
	typ := flags & typeMask
	switch typ {
	case lib.SQLITE_OPEN_MAIN_DB:
		ok = g.isMain(name)
	case lib.SQLITE_OPEN_MAIN_JOURNAL:
		ok = g.isSidecar(name, "-journal")
	case lib.SQLITE_OPEN_WAL:
		ok = g.isSidecar(name, "-wal")
	case lib.SQLITE_OPEN_SUPER_JOURNAL:
		// SQLite reads super-journals, and the child journals they list,
		// while it plays back a hot journal. Writing one needs a second
		// database in the transaction, which this VFS never opens.
		ok = flags&(lib.SQLITE_OPEN_READWRITE|lib.SQLITE_OPEN_CREATE) == 0
	default:
		ok = false
	}
	if !ok {
		return nil, 0, lib.SQLITE_AUTH
	}
	if t := openTrace.Load(); t != nil {
		(*t)(rel, flags)
	}
	return g.openFile(rel, typ, flags)
}

// xAccess answers SQLite's existence probe for name. Only
// SQLITE_ACCESS_EXISTS is answered from the file system: an entry exists
// when it is not a regular file or holds at least one byte, so a zero-length
// -wal counts as absent, as natively. A name outside the workspace directory
// does not exist. SQLITE_ACCESS_READWRITE, which only PRAGMA
// temp_store_directory asks, answers false and touches nothing.
func (g *Gen) xAccess(name string, flags int32) (bool, int32) {
	if flags != lib.SQLITE_ACCESS_EXISTS {
		return false, lib.SQLITE_OK
	}
	rel, ok := g.m.rel(name)
	if !ok {
		return false, lib.SQLITE_OK
	}
	return g.exists(rel), lib.SQLITE_OK
}

// xDelete removes the file name. A name outside the workspace directory, or
// a missing file, returns SQLITE_IOERR_DELETE_NOENT and removes nothing. A
// directory is never removed. syncDir asks for the directory to be synced
// afterwards.
func (g *Gen) xDelete(name string, syncDir bool) int32 {
	rel, ok := g.m.rel(name)
	if !ok {
		return lib.SQLITE_IOERR_DELETE_NOENT
	}
	return g.unlink(rel, syncDir)
}

// splitRel splits a root-relative name into its directory, "." for the root
// itself, and its last element.
func splitRel(rel string) (dir, base string) {
	return filepath.Dir(rel), filepath.Base(rel)
}
