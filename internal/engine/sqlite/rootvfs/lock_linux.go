//go:build linux

package rootvfs

import (
	"io"

	"golang.org/x/sys/unix"
	lib "modernc.org/sqlite/lib"
)

// The OFD lock scheme. An open file description lock belongs to the
// descriptor that placed it, not to the process, and closing another
// descriptor of the same file leaves it in place. So each database file
// locks as a process of its own would: unixLock and posixUnlock for a
// process with one connection, with no in-process table and no deferred
// closes. Two files of this process conflict with each other as two
// processes do. The byte layout is native SQLite's, and OFD and POSIX locks
// share one lock space, so a native process using POSIX locks sees these.
//
// Database files still count in the identity table: a journal or WAL open
// of an open database is refused under either scheme.

func init() { ofdProbe = probeOFD }

// probeOFD reports whether fd takes OFD locks. Kernels before 3.15, and
// file systems that refuse OFD locks, fail F_OFD_GETLK with EINVAL.
func probeOFD(fd int) bool {
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: pendingByte, Len: 1}
	return unix.FcntlFlock(uintptr(fd), unix.F_OFD_GETLK, &lk) == nil
}

// lockTo, unlockTo, reservedHeld and closeDB serve a database file's locks
// with the scheme it was opened with. closeDB is the same for both: an OFD
// file never holds a lock in the identity table, so its descriptor closes at
// once.

func (f *file) lockTo(level int32) int32 {
	if f.scheme == schemeOFD {
		return f.ofdLock(level)
	}
	return f.posixLock(level)
}

func (f *file) unlockTo(level int32) int32 {
	if f.scheme == schemeOFD {
		return f.ofdUnlock(level)
	}
	return f.posixUnlock(level)
}

func (f *file) reservedHeld() (bool, int32) {
	if f.scheme == schemeOFD {
		return f.ofdCheckReserved()
	}
	return f.posixCheckReserved()
}

func (f *file) closeDB() { f.closeLocked() }

// setOFDLock applies one OFD lock to the file.
func (f *file) setOFDLock(typ int16, start, length int64) error {
	if p := lockFault.Load(); p != nil && typ != unix.F_UNLCK {
		return *p
	}
	lk := unix.Flock_t{Type: typ, Whence: io.SeekStart, Start: start, Len: length}
	return unix.FcntlFlock(uintptr(f.h.fd), unix.F_OFD_SETLK, &lk)
}

// ofdLock raises the file's lock to level, as unixLock does for a process
// with one connection:
//
//	UNLOCKED -> SHARED
//	SHARED -> RESERVED
//	SHARED -> EXCLUSIVE
//	RESERVED -> (PENDING) -> EXCLUSIVE
//	PENDING -> EXCLUSIVE
//
// SHARED read-locks the pending byte, read-locks the shared range and
// releases the pending byte. RESERVED write-locks the reserved byte. EXCLUSIVE
// write-locks the pending byte, then write-locks the shared range; if that
// fails, the file keeps PENDING.
func (f *file) ofdLock(level int32) int32 {
	if f.lock >= level {
		return lib.SQLITE_OK
	}

	// The pending byte guards both SHARED (released again below) and the
	// step from RESERVED to EXCLUSIVE.
	if level == lockShared || (level == lockExclusive && f.lock == lockReserved) {
		typ := int16(unix.F_RDLCK)
		if level != lockShared {
			typ = unix.F_WRLCK
		}
		if err := f.setOFDLock(typ, pendingByte, 1); err != nil {
			return lockErrRC(err, lib.SQLITE_IOERR_LOCK)
		}
		if level == lockExclusive {
			f.lock = lockPending
		}
	}

	rc := int32(lib.SQLITE_OK)
	if level == lockShared {
		if err := f.setOFDLock(unix.F_RDLCK, sharedFirst, sharedSize); err != nil {
			rc = lockErrRC(err, lib.SQLITE_IOERR_LOCK)
		}
		if err := f.setOFDLock(unix.F_UNLCK, pendingByte, 1); err != nil && rc == lib.SQLITE_OK {
			rc = lib.SQLITE_IOERR_UNLOCK
		}
	} else {
		start, length := int64(reservedByte), int64(1)
		if level == lockExclusive {
			start, length = sharedFirst, sharedSize
		}
		if err := f.setOFDLock(unix.F_WRLCK, start, length); err != nil {
			rc = lockErrRC(err, lib.SQLITE_IOERR_LOCK)
		}
	}
	if rc == lib.SQLITE_OK {
		f.lock = level
	}
	return rc
}

// ofdUnlock lowers the file's lock to level, lockShared or lockNone, as
// posixUnlock does for a process with one connection.
func (f *file) ofdUnlock(level int32) int32 {
	if f.lock <= level {
		return lib.SQLITE_OK
	}
	if f.lock > lockShared {
		if level == lockShared {
			if err := f.setOFDLock(unix.F_RDLCK, sharedFirst, sharedSize); err != nil {
				// Only a process that ignores the protocol could hold a
				// conflicting lock here.
				return lib.SQLITE_IOERR_RDLOCK
			}
		}
		if err := f.setOFDLock(unix.F_UNLCK, pendingByte, 2); err != nil {
			return lib.SQLITE_IOERR_UNLOCK
		}
	}
	if level == lockNone {
		if err := f.setOFDLock(unix.F_UNLCK, 0, 0); err != nil {
			f.lock = lockNone
			return lib.SQLITE_IOERR_UNLOCK
		}
	}
	f.lock = level
	return lib.SQLITE_OK
}

// ofdCheckReserved reports whether this file holds RESERVED or more, or any
// other descriptor, in this process or another, holds the reserved byte.
func (f *file) ofdCheckReserved() (bool, int32) {
	if f.lock > lockShared {
		return true, lib.SQLITE_OK
	}
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: reservedByte, Len: 1}
	if err := unix.FcntlFlock(uintptr(f.h.fd), unix.F_OFD_GETLK, &lk); err != nil {
		return false, lib.SQLITE_IOERR_CHECKRESERVEDLOCK
	}
	return lk.Type != unix.F_UNLCK, lib.SQLITE_OK
}
