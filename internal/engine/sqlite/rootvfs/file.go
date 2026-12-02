//go:build linux || darwin || windows

package rootvfs

import (
	"sync/atomic"

	lib "modernc.org/sqlite/lib"
)

// syncTrace, when set, sees each sync call this package makes: "fullfsync"
// or "fsync". Tests only.
var syncTrace atomic.Pointer[func(call string)]

func traceSync(call string) {
	if t := syncTrace.Load(); t != nil {
		(*t)(call)
	}
}

// file is the state of one open VFS file. Its handle is in the cfile SQLite
// allocated for it. SQLite calls one file's methods from one connection at a
// time.
type file struct {
	g   *Gen
	h   osHandle // the open descriptor
	typ int32    // SQLite's file type (SQLITE_OPEN_MAIN_DB, ...)
	rel string   // root-relative name; "" for a temporary file
	id  fileID   // file identity; zero for a temporary file
	db  bool     // a database file, which takes locks

	ctrl  uint8 // ctrl* bits
	chunk int32 // SQLITE_FCNTL_CHUNK_SIZE; 0 when unset

	devSet  bool  // devChar is computed
	devChar int32 // device characteristics, fixed at their first use, as natively

	// Locks, for database files only.
	lock   int32      // this file's lock level (lockNone ... lockExclusive)
	scheme lockScheme // how the locks reach the operating system
	node   *inode     // the process-wide state of the file's identity

	// WAL shared memory, for database files only: nil until the first
	// xShmMap and after xShmUnmap.
	shm *shmConn
}

// ctrl bits of a file.
const (
	ctrlPSOW       uint8 = 1 << iota // SQLITE_FCNTL_POWERSAFE_OVERWRITE
	ctrlPersistWAL                   // SQLITE_FCNTL_PERSIST_WAL
	ctrlDirSync                      // sync the directory at the next xSync
)

// readErrRC maps a read error to its result code, as unixRead does: errors that
// mean the file system is damaged give SQLITE_IOERR_CORRUPTFS.
func readErrRC(err error) int32 {
	if corruptFS(err) {
		return lib.SQLITE_IOERR_CORRUPTFS
	}
	return lib.SQLITE_IOERR_READ
}

// xRead reads len(b) bytes at off. A short read fills the rest of b with
// zeros and returns SQLITE_IOERR_SHORT_READ.
func (f *file) xRead(b []byte, off int64) int32 {
	n, err := f.h.readAt(b, off)
	switch {
	case err != nil:
		return readErrRC(err)
	case n < len(b):
		clear(b[n:])
		return lib.SQLITE_IOERR_SHORT_READ
	}
	return lib.SQLITE_OK
}

// xWrite writes b at off. A full disk, or a write that makes no progress,
// returns SQLITE_FULL, as natively.
func (f *file) xWrite(b []byte, off int64) int32 {
	n, err := f.h.writeAt(b, off)
	switch {
	case n == len(b):
		return lib.SQLITE_OK
	case err != nil && !noSpace(err):
		return lib.SQLITE_IOERR_WRITE
	}
	return lib.SQLITE_FULL
}

// xTruncate truncates the file to size, rounded up to the chunk size when
// one is set.
func (f *file) xTruncate(size int64) int32 {
	if f.chunk > 0 {
		c := int64(f.chunk)
		size = (size + c - 1) / c * c
	}
	if err := f.h.truncate(size); err != nil {
		return lib.SQLITE_IOERR_TRUNCATE
	}
	return lib.SQLITE_OK
}

// xSync syncs the file, and its directory once after a journal is created.
func (f *file) xSync(flags int32) int32 {
	full := flags&0x0F == lib.SQLITE_SYNC_FULL
	dataOnly := flags&lib.SQLITE_SYNC_DATAONLY != 0
	if err := syncFile(f.h, full, dataOnly); err != nil {
		return lib.SQLITE_IOERR_FSYNC
	}
	if f.ctrl&ctrlDirSync != 0 {
		dir, _ := splitRel(f.rel)
		f.g.syncDir(dir)
		f.ctrl &^= ctrlDirSync
	}
	return lib.SQLITE_OK
}

// xFileSize returns the file's size. A one-byte file reports zero bytes, as
// natively (some file systems leave such files behind).
func (f *file) xFileSize() (int64, int32) {
	st, err := f.h.stat()
	if err != nil {
		return 0, lib.SQLITE_IOERR_FSTAT
	}
	if st.size == 1 {
		return 0, lib.SQLITE_OK
	}
	return st.size, lib.SQLITE_OK
}

// sizeHint grows the file towards size in whole chunks when a chunk size is
// set, as fcntlSizeHint does without posix_fallocate: it writes one byte at
// the end of each file-system block.
func (f *file) sizeHint(size int64) int32 {
	if f.chunk <= 0 {
		return lib.SQLITE_OK
	}
	st, err := f.h.stat()
	if err != nil {
		return lib.SQLITE_IOERR_FSTAT
	}
	c := int64(f.chunk)
	want := (size + c - 1) / c * c
	if want <= st.size {
		return lib.SQLITE_OK
	}
	blk := st.blksize
	if blk <= 0 {
		blk = 4096
	}
	for w := st.size/blk*blk + blk - 1; w < want+blk-1; w += blk {
		if w >= want {
			w = want - 1
		}
		if n, _ := f.h.writeAt([]byte{0}, w); n != 1 {
			return lib.SQLITE_IOERR_WRITE
		}
	}
	return lib.SQLITE_OK
}

// setChunkSize sets SQLITE_FCNTL_CHUNK_SIZE.
func (f *file) setChunkSize(n int32) { f.chunk = n }

// modeBit implements the boolean file controls: a negative arg asks for the
// current value, 0 clears the bit and anything else sets it. It returns what
// SQLite reads back from the argument.
func (f *file) modeBit(bit uint8, arg int32) int32 {
	switch {
	case arg < 0:
		if f.ctrl&bit != 0 {
			return 1
		}
		return 0
	case arg == 0:
		f.ctrl &^= bit
	default:
		f.ctrl |= bit
	}
	return arg
}

// lockState returns the file's lock level (SQLITE_FCNTL_LOCKSTATE).
func (f *file) lockState() int32 { return f.lock }

// xSectorSize returns SQLITE_DEFAULT_SECTOR_SIZE, as the native unix VFS
// does.
func (f *file) xSectorSize() int32 { return lib.SQLITE_DEFAULT_SECTOR_SIZE }

// xDeviceCharacteristics returns what the native unix VFS returns: subpage
// reads, and power-safe overwrite unless it was turned off before the first
// call.
func (f *file) xDeviceCharacteristics() int32 {
	if !f.devSet {
		f.devChar = lib.SQLITE_IOCAP_SUBPAGE_READ
		if f.ctrl&ctrlPSOW != 0 {
			f.devChar |= lib.SQLITE_IOCAP_POWERSAFE_OVERWRITE
		}
		f.devSet = true
	}
	return f.devChar
}

// xLock raises the file's lock to level. Only database files take locks; the
// others succeed at once, as native journals and temporary files do.
func (f *file) xLock(level int32) int32 {
	if !f.db {
		return lib.SQLITE_OK
	}
	return f.lockTo(level)
}

// xUnlock lowers the file's lock to level, lockShared or lockNone.
func (f *file) xUnlock(level int32) int32 {
	if !f.db {
		return lib.SQLITE_OK
	}
	return f.unlockTo(level)
}

// xCheckReservedLock reports whether any connection, in this process or
// another, holds a RESERVED or higher lock on the file.
func (f *file) xCheckReservedLock() (bool, int32) {
	if !f.db {
		return false, lib.SQLITE_OK
	}
	return f.reservedHeld()
}

// xClose releases the file's locks and closes it. A database file whose
// identity still has locks in this process keeps its descriptor open until
// they are released, because closing it would release them.
func (f *file) xClose() int32 {
	// SQLite unmaps shared memory before it closes the file; this only
	// keeps a missed unmap from leaking the -shm descriptor.
	f.xShmUnmap(false)
	if f.db {
		f.unlockTo(lockNone)
		f.closeDB()
		return lib.SQLITE_OK
	}
	f.h.close()
	return lib.SQLITE_OK
}
