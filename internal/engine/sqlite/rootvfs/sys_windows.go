//go:build windows

package rootvfs

import lib "modernc.org/sqlite/lib"

// Server-mode SQLite on Windows needs its own descriptors, locks and file
// checks, which are not written yet. Until then Open refuses with
// ErrUnsupported, and the platform seam below only lets the package build:
// nothing calls it, because no generation is ever registered.
func init() { platformErr = ErrUnsupported }

type osHandle struct{}

func (osHandle) close()                             {}
func (osHandle) readAt([]byte, int64) (int, error)  { return 0, ErrUnsupported }
func (osHandle) writeAt([]byte, int64) (int, error) { return 0, ErrUnsupported }
func (osHandle) truncate(int64) error               { return ErrUnsupported }
func (osHandle) stat() (fileStat, error)            { return fileStat{}, ErrUnsupported }

type fileID struct{}

type fileStat struct {
	size, blksize int64
}

type inode struct{}

func corruptFS(error) bool                   { return false }
func noSpace(error) bool                     { return false }
func syncFile(osHandle, bool, bool) error    { return ErrUnsupported }
func openDescriptors() []uintptr             { return nil }
func pendingCount() int                      { return 0 }
func (g *Gen) exists(string) bool            { return false }
func (g *Gen) unlink(string, bool) int32     { return lib.SQLITE_IOERR_DELETE }
func (g *Gen) syncDir(string)                {}
func (g *Gen) openTemp(int32) (*file, int32) { return nil, lib.SQLITE_CANTOPEN }
func (f *file) hasMoved() bool               { return false }
func (f *file) lockTo(int32) int32           { return lib.SQLITE_IOERR_LOCK }
func (f *file) unlockTo(int32) int32         { return lib.SQLITE_IOERR_UNLOCK }
func (f *file) reservedHeld() (bool, int32)  { return false, lib.SQLITE_IOERR_CHECKRESERVEDLOCK }
func (f *file) closeDB()                     {}

func (g *Gen) openFile(string, int32, int32) (*file, int32, int32) {
	return nil, 0, lib.SQLITE_CANTOPEN
}
