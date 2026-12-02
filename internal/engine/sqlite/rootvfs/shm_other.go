//go:build !(linux || darwin)

package rootvfs

import lib "modernc.org/sqlite/lib"

// WAL shared memory exists only on Unix so far. Elsewhere no generation is
// ever registered, so these methods are never reached; they let abi.go and
// file.go build.

type shmConn struct{}

func (f *file) xShmMap(int32, int32, bool) (uintptr, int32) { return 0, lib.SQLITE_IOERR_SHMMAP }
func (f *file) xShmLock(int32, int32, int32) int32          { return lib.SQLITE_IOERR_SHMLOCK }
func (f *file) xShmBarrier()                                {}
func (f *file) xShmUnmap(bool) int32                        { return lib.SQLITE_OK }
