package rootvfs

import lib "modernc.org/sqlite/lib"

// The wal-index locks, as native SQLite lays them out in the -shm file:
// eight lock slots at bytes 120 to 127 (the WAL write lock, the checkpoint
// lock, the recovery lock and five read marks), then the dead-man switch at
// byte 128, which every process that has the file open holds shared. Other
// processes that open the same database natively see the same bytes.
const (
	shmNLock = 8                   // SQLITE_SHM_NLOCK
	shmBase  = (22 + shmNLock) * 4 // the first slot's byte, 120
	shmDMS   = shmBase + shmNLock  // the dead-man switch, 128
)

// shmLockType is an operating-system lock on -shm bytes.
type shmLockType uint8

const (
	shmUnlock shmLockType = iota
	shmRead
	shmWrite
)

// shmSys applies operating-system locks to a -shm file's lock slots for
// shmSlots.lock.
type shmSys interface {
	// sysLock locks or unlocks slots [ofst, ofst+n) for the whole process
	// and returns SQLITE_BUSY if another process holds a conflicting lock.
	sysLock(typ shmLockType, ofst, n int32) int32
}

// shmSlots is the in-process state of a -shm file's eight lock slots,
// shared by every connection of this process that has the file mapped:
// 0 is unlocked, -1 is held exclusively by one connection, and n > 0 is
// held shared by n connections. The operating-system lock on a slot is
// taken by the first connection and released by the last.
type shmSlots [shmNLock]int32

// shmHeld is the slots one connection holds: one bit per slot.
type shmHeld struct {
	shared, excl uint16
}

// lock changes connection c's locks on slots [ofst, ofst+n), as unixShmLock
// does. flags is SQLITE_SHM_LOCK or SQLITE_SHM_UNLOCK with SQLITE_SHM_SHARED
// or SQLITE_SHM_EXCLUSIVE. A slot that another connection of this process
// holds in a conflicting way returns SQLITE_BUSY without asking the
// operating system; sys answers for other processes. The caller holds the
// node's mutex.
//
// As natively, a connection may go from unlocked to shared and back, or from
// unlocked to exclusive and back, but never between shared and exclusive.
func (s *shmSlots) lock(c *shmHeld, ofst, n, flags int32, sys shmSys) int32 {
	switch flags {
	case lib.SQLITE_SHM_LOCK | lib.SQLITE_SHM_SHARED, lib.SQLITE_SHM_UNLOCK | lib.SQLITE_SHM_SHARED:
		if n != 1 {
			return lib.SQLITE_IOERR_SHMLOCK
		}
	case lib.SQLITE_SHM_LOCK | lib.SQLITE_SHM_EXCLUSIVE, lib.SQLITE_SHM_UNLOCK | lib.SQLITE_SHM_EXCLUSIVE:
	default:
		return lib.SQLITE_IOERR_SHMLOCK
	}
	if ofst < 0 || n < 1 || ofst+n > shmNLock {
		return lib.SQLITE_IOERR_SHMLOCK
	}
	mask := uint16(1<<(ofst+n) - 1<<ofst)
	unlock := flags&lib.SQLITE_SHM_UNLOCK != 0
	shared := flags&lib.SQLITE_SHM_SHARED != 0

	// Nothing to do: an unlock of slots c does not hold, or a shared lock c
	// already holds. SQLite never asks for an exclusive lock it holds.
	if unlock && (c.excl|c.shared)&mask == 0 || !unlock && shared && c.shared&mask != 0 {
		return lib.SQLITE_OK
	}

	rc := int32(lib.SQLITE_OK)
	switch {
	case unlock:
		// Other connections of this process may share the slot: then only
		// this connection's count goes.
		if shared && s[ofst] > 1 {
			s[ofst]--
			c.shared &^= mask
			return lib.SQLITE_OK
		}
		rc = sys.sysLock(shmUnlock, ofst, n)
		if rc == lib.SQLITE_OK {
			clear(s[ofst : ofst+n])
			c.shared &^= mask
			c.excl &^= mask
		}
	case shared:
		switch {
		case s[ofst] < 0:
			// Another connection of this process holds it exclusively.
			rc = lib.SQLITE_BUSY
		case s[ofst] == 0:
			rc = sys.sysLock(shmRead, ofst, n)
		}
		if rc == lib.SQLITE_OK {
			c.shared |= mask
			s[ofst]++
		}
	default:
		for _, v := range s[ofst : ofst+n] {
			if v != 0 {
				// Another connection of this process holds a slot.
				return lib.SQLITE_BUSY
			}
		}
		rc = sys.sysLock(shmWrite, ofst, n)
		if rc == lib.SQLITE_OK {
			c.excl |= mask
			for i := ofst; i < ofst+n; i++ {
				s[i] = -1
			}
		}
	}
	return rc
}
