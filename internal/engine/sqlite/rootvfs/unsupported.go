//go:build !(linux || darwin || windows)

package rootvfs

import lib "modernc.org/sqlite/lib"

// Server-mode SQLite is built and tested only on Linux, macOS and Windows,
// the release targets. Elsewhere Open refuses with ErrUnsupported.
func init() { platformErr = ErrUnsupported }

// newMapping is never reached here, because Open refuses first.
func newMapping(string) (mapping, error) { return mapping{}, ErrUnsupported }

// The VFS methods below are never reached either: no generation is ever
// registered. They exist so that abi.go builds on every platform.

type file struct{ g *Gen }

const (
	ctrlPSOW uint8 = 1 << iota
	ctrlPersistWAL
)

func openDescriptors() []uintptr { return nil }

func (g *Gen) xOpen(string, bool, int32) (*file, int32, int32) { return nil, 0, lib.SQLITE_CANTOPEN }
func (g *Gen) xDelete(string, bool) int32                      { return lib.SQLITE_IOERR_DELETE }
func (g *Gen) xAccess(string, int32) (bool, int32)             { return false, lib.SQLITE_IOERR_ACCESS }
func (g *Gen) xFullPathname(string) (string, int32)            { return "", lib.SQLITE_CANTOPEN }

func (f *file) xClose() int32                     { return lib.SQLITE_OK }
func (f *file) xRead([]byte, int64) int32         { return lib.SQLITE_IOERR_READ }
func (f *file) xWrite([]byte, int64) int32        { return lib.SQLITE_IOERR_WRITE }
func (f *file) xTruncate(int64) int32             { return lib.SQLITE_IOERR_TRUNCATE }
func (f *file) xSync(int32) int32                 { return lib.SQLITE_IOERR_FSYNC }
func (f *file) xFileSize() (int64, int32)         { return 0, lib.SQLITE_IOERR_FSTAT }
func (f *file) xLock(int32) int32                 { return lib.SQLITE_IOERR_LOCK }
func (f *file) xUnlock(int32) int32               { return lib.SQLITE_IOERR_UNLOCK }
func (f *file) xCheckReservedLock() (bool, int32) { return false, lib.SQLITE_IOERR_CHECKRESERVEDLOCK }
func (f *file) lockState() int32                  { return 0 }
func (f *file) sizeHint(int64) int32              { return lib.SQLITE_IOERR }
func (f *file) setChunkSize(int32)                {}
func (f *file) hasMoved() bool                    { return false }
func (f *file) modeBit(uint8, int32) int32        { return 0 }
func (f *file) xSectorSize() int32                { return lib.SQLITE_DEFAULT_SECTOR_SIZE }
func (f *file) xDeviceCharacteristics() int32     { return 0 }
