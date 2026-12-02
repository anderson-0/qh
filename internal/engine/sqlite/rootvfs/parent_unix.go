//go:build linux || darwin

package rootvfs

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// The held parent. Each generation opens the directory of its database
// through the root once, at the first main-file open it accepts, and keeps
// it until teardown. Names in that directory (the database, its journal and
// WAL file, and super-journals beside it) are then served with
// single-element *at calls on that descriptor, without walking the path
// again. A symlink there is never followed by an open; a stat of one falls
// back to the root walk, which follows links that stay inside the root.
// Names in any other directory use the root walk.
//
// Containment rests on the descriptor having been opened through the root.
// After a rename of the directory, the database's sidecars stay beside the
// open file instead of following the old name.

func noRelease() {}

// openDir opens the root-relative directory dir through the root, without
// blocking if it is not a directory.
func (g *Gen) openDir(dir string) (*os.File, int, error) {
	testHook(OpOpenParent, dir)
	f, err := g.root.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, -1, err
	}
	fd, err := fdOf(f)
	if err != nil {
		f.Close()
		return nil, -1, err
	}
	return f, fd, nil
}

// held returns the held parent when it is the directory dir, or nil.
func (g *Gen) held(dir string) *heldDir {
	if p := g.parent.Load(); p != nil && p.dir == dir {
		return p
	}
	return nil
}

// mainDir returns a descriptor for dir, the directory of an accepted main
// file. The first call opens it through the root and holds it for the
// generation. release closes what mainDir opened and must be called.
// walkOnly, which only the cost report sets, never holds it, so every name
// goes through the root walk, as the design without the held parent did.
func (g *Gen) mainDir(dir string) (fd int, release func(), err error) {
	if g.parent.Load() == nil && !g.walkOnly {
		g.parentMu.Lock()
		defer g.parentMu.Unlock()
		if g.parent.Load() == nil {
			f, fd, err := g.openDir(dir)
			if err != nil {
				return -1, noRelease, err
			}
			g.parent.Store(&heldDir{dir: dir, f: f, fd: fd})
			return fd, noRelease, nil
		}
	}
	return g.dirFor(dir)
}

// dirFor returns a descriptor for the root-relative directory dir: the held
// parent when it is that directory, else dir opened through the root.
// release closes what dirFor opened and must be called.
func (g *Gen) dirFor(dir string) (fd int, release func(), err error) {
	if p := g.held(dir); p != nil {
		return p.fd, noRelease, nil
	}
	f, fd, err := g.openDir(dir)
	if err != nil {
		return -1, noRelease, err
	}
	return fd, func() { f.Close() }, nil
}

// statName returns the state of the entry rel, following symlinks only
// inside the root. A name in the held parent's directory is checked with
// fstatat on it; a symlink there, and every other name, goes through the
// root walk.
func (g *Gen) statName(rel string) (fileStat, error) {
	dir, base := splitRel(rel)
	testHook(OpStat, rel)
	if p := g.held(dir); p != nil {
		var st unix.Stat_t
		if err := unix.Fstatat(p.fd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fileStat{}, err
		}
		if s := toFileStat(&st); !s.symlink() {
			return s, nil
		}
	}
	fi, err := g.root.Stat(rel)
	if err != nil {
		return fileStat{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStat{}, syscall.EINVAL
	}
	return sysFileStat(st), nil
}

// exists answers xAccess(SQLITE_ACCESS_EXISTS) for rel, as unixAccess does.
func (g *Gen) exists(rel string) bool {
	st, err := g.statName(rel)
	return err == nil && (!st.regular() || st.size > 0)
}

// hasMoved reports whether the file's name no longer leads to the file
// SQLite has open, as fileHasMoved does for database files. Other files
// never report a move.
func (f *file) hasMoved() bool {
	if f.node == nil {
		return false
	}
	st, err := f.g.statName(f.rel)
	return err != nil || st.id != f.id
}

// syncDir syncs the root-relative directory dir. Failures are ignored, as
// unixSync ignores them: some file systems cannot sync a directory.
func (g *Gen) syncDir(dir string) {
	testHook(OpDirSync, dir)
	d, release, err := g.dirFor(dir)
	if err != nil {
		return
	}
	defer release()
	syncFile(osHandle{fd: d}, false, false)
}
