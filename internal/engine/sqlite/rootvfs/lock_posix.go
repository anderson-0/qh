//go:build linux || darwin

package rootvfs

import (
	"errors"
	"io"
	"sync"

	"golang.org/x/sys/unix"
	lib "modernc.org/sqlite/lib"
)

// The POSIX lock scheme, ported from the native unix VFS (unixLock,
// posixUnlock, unixCheckReservedLock and unixClose).
//
// POSIX record locks belong to the process, not to a descriptor, and closing
// any descriptor of a file releases all of the process's locks on it. So, as
// natively, one inode per file identity counts the process's shared locks
// across connections, takes and releases the operating-system locks for all
// of them, and keeps the descriptors of closed files open while the process
// still holds locks on that file.

// lockTo, unlockTo, reservedHeld and closeDB, which serve a database file's
// locks with the scheme it was opened with, are in lock_darwin.go and
// lock_linux.go.

// inode is the process-wide state of one database file identity.
type inode struct {
	id   fileID
	nRef int // open database files with this identity; guarded by inodes

	mu      sync.Mutex // guards the fields below
	level   int32      // the process's lock level on the file
	nShared int        // files holding SHARED or more
	nLock   int        // files holding any lock
	pending []osHandle // closed descriptors waiting for nLock to reach 0
}

// inodes maps identities to the inodes of database files open through this
// package. Lock order: inodes, then an inode's mu.
var inodes = struct {
	sync.Mutex
	m map[fileID]*inode
}{m: map[fileID]*inode{}}

// attachInode returns the inode for id, creating it if needed, and counts
// one more open database file for it.
func attachInode(id fileID) *inode {
	inodes.Lock()
	defer inodes.Unlock()
	n := inodes.m[id]
	if n == nil {
		n = &inode{id: id}
		inodes.m[id] = n
	}
	n.nRef++
	return n
}

// dbOpen reports whether a database file with identity id is open through
// this package. A journal or WAL open of such a file is refused: opening and
// closing a descriptor of it would release the process's locks on the
// database.
func dbOpen(id fileID) bool {
	inodes.Lock()
	defer inodes.Unlock()
	return inodes.m[id] != nil
}

// releaseFD closes h, a descriptor of a file with identity id, unless the
// process holds locks on that file: then the close waits until they are
// released.
func releaseFD(h osHandle, id fileID) {
	inodes.Lock()
	defer inodes.Unlock()
	if n := inodes.m[id]; n != nil {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.nLock > 0 {
			n.pending = append(n.pending, h)
			return
		}
	}
	h.close()
}

// closeLocked closes a database file whose locks are already released, as
// unixClose does: its descriptor waits while other files of the same
// identity hold locks, and the inode goes once its last file closes.
func (f *file) closeLocked() {
	n := f.node
	inodes.Lock()
	defer inodes.Unlock()
	n.mu.Lock()
	if n.nLock > 0 {
		n.pending = append(n.pending, f.h)
	} else {
		f.h.close()
	}
	n.mu.Unlock()
	n.nRef--
	if n.nRef == 0 {
		n.mu.Lock()
		n.closePending()
		n.mu.Unlock()
		delete(inodes.m, n.id)
	}
}

// closePending closes the descriptors whose close was deferred. The caller
// holds n.mu.
func (n *inode) closePending() {
	for _, h := range n.pending {
		h.close()
	}
	n.pending = nil
}

// setLock applies one POSIX record lock to the file.
func (f *file) setLock(typ int16, start, length int64) error {
	if p := lockFault.Load(); p != nil && typ != unix.F_UNLCK {
		return *p
	}
	lk := unix.Flock_t{Type: typ, Whence: io.SeekStart, Start: start, Len: length}
	return unix.FcntlFlock(uintptr(f.h.fd), unix.F_SETLK, &lk)
}

// lockErrRC maps a failed lock call, as sqliteErrorFromPosixError does:
// contention is SQLITE_BUSY.
func lockErrRC(err error, ioerr int32) int32 {
	var errno unix.Errno
	if errors.As(err, &errno) {
		switch errno {
		case unix.EACCES, unix.EAGAIN, unix.ETIMEDOUT, unix.EBUSY, unix.EINTR, unix.ENOLCK:
			return lib.SQLITE_BUSY
		case unix.EPERM:
			return lib.SQLITE_PERM
		}
	}
	return ioerr
}

// posixLock raises the file's lock to level, as unixLock does:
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
func (f *file) posixLock(level int32) int32 {
	if f.lock >= level {
		return lib.SQLITE_OK
	}
	n := f.node
	n.mu.Lock()
	defer n.mu.Unlock()

	// Another file of this process holds a lock that precludes this one.
	if f.lock != n.level && (n.level >= lockPending || level > lockShared) {
		return lib.SQLITE_BUSY
	}

	// Another file of this process already holds SHARED or RESERVED: share
	// its operating-system lock.
	if level == lockShared && (n.level == lockShared || n.level == lockReserved) {
		f.lock = lockShared
		n.nShared++
		n.nLock++
		return lib.SQLITE_OK
	}

	// The pending byte guards both SHARED (released again below) and the
	// step from RESERVED to EXCLUSIVE.
	if level == lockShared || (level == lockExclusive && f.lock == lockReserved) {
		typ := int16(unix.F_RDLCK)
		if level != lockShared {
			typ = unix.F_WRLCK
		}
		if err := f.setLock(typ, pendingByte, 1); err != nil {
			return lockErrRC(err, lib.SQLITE_IOERR_LOCK)
		}
		if level == lockExclusive {
			f.lock = lockPending
			n.level = lockPending
		}
	}

	rc := int32(lib.SQLITE_OK)
	switch {
	case level == lockShared:
		if err := f.setLock(unix.F_RDLCK, sharedFirst, sharedSize); err != nil {
			rc = lockErrRC(err, lib.SQLITE_IOERR_LOCK)
		}
		if err := f.setLock(unix.F_UNLCK, pendingByte, 1); err != nil && rc == lib.SQLITE_OK {
			rc = lib.SQLITE_IOERR_UNLOCK
		}
		if rc != lib.SQLITE_OK {
			return rc
		}
		f.lock = lockShared
		n.nLock++
		n.nShared = 1
	case level == lockExclusive && n.nShared > 1:
		// Another file of this process still holds SHARED.
		rc = lib.SQLITE_BUSY
	default:
		start, length := int64(reservedByte), int64(1)
		if level == lockExclusive {
			start, length = sharedFirst, sharedSize
		}
		if err := f.setLock(unix.F_WRLCK, start, length); err != nil {
			rc = lockErrRC(err, lib.SQLITE_IOERR_LOCK)
		}
	}
	if rc == lib.SQLITE_OK {
		f.lock = level
		n.level = level
	}
	return rc
}

// posixUnlock lowers the file's lock to level, lockShared or lockNone, as
// posixUnlock does natively. The operating-system lock goes only when the
// last file of this process releases it, and deferred closes run once no
// file holds a lock.
func (f *file) posixUnlock(level int32) int32 {
	if f.lock <= level {
		return lib.SQLITE_OK
	}
	n := f.node
	n.mu.Lock()
	rc := int32(lib.SQLITE_OK)
	func() {
		if f.lock > lockShared {
			if level == lockShared {
				if err := f.setLock(unix.F_RDLCK, sharedFirst, sharedSize); err != nil {
					// Only a process that ignores the protocol could
					// hold a conflicting lock here.
					rc = lib.SQLITE_IOERR_RDLOCK
					return
				}
			}
			if err := f.setLock(unix.F_UNLCK, pendingByte, 2); err != nil {
				rc = lib.SQLITE_IOERR_UNLOCK
				return
			}
			n.level = lockShared
		}
		if level == lockNone {
			n.nShared--
			if n.nShared == 0 {
				if err := f.setLock(unix.F_UNLCK, 0, 0); err != nil {
					rc = lib.SQLITE_IOERR_UNLOCK
					f.lock = lockNone
				}
				n.level = lockNone
			}
			n.nLock--
			if n.nLock == 0 {
				n.closePending()
			}
		}
	}()
	n.mu.Unlock()
	if rc == lib.SQLITE_OK {
		f.lock = level
	}
	return rc
}

// posixCheckReserved reports whether this process holds RESERVED or more on
// the file, or another process holds the reserved byte.
func (f *file) posixCheckReserved() (bool, int32) {
	n := f.node
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.level > lockShared {
		return true, lib.SQLITE_OK
	}
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: reservedByte, Len: 1}
	if err := unix.FcntlFlock(uintptr(f.h.fd), unix.F_GETLK, &lk); err != nil {
		return false, lib.SQLITE_IOERR_CHECKRESERVEDLOCK
	}
	return lk.Type != unix.F_UNLCK, lib.SQLITE_OK
}

// pendingCount returns the number of descriptors whose close is deferred.
func pendingCount() int {
	inodes.Lock()
	defer inodes.Unlock()
	c := 0
	for _, n := range inodes.m {
		n.mu.Lock()
		c += len(n.pending)
		n.mu.Unlock()
	}
	return c
}
