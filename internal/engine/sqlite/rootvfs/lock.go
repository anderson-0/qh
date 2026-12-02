package rootvfs

import (
	"sync"
	"sync/atomic"
)

// SQLite's lock levels for a database file, as xLock and xUnlock name them.
const (
	lockNone      int32 = 0
	lockShared    int32 = 1
	lockReserved  int32 = 2
	lockPending   int32 = 3
	lockExclusive int32 = 4
)

// The byte layout of the locks on a database file, as native SQLite uses it:
// the pending byte, the reserved byte after it, and the 510-byte shared range
// after that. Other processes that open the same file natively see the same
// bytes.
const (
	pendingByte  = 0x40000000
	reservedByte = pendingByte + 1
	sharedFirst  = pendingByte + 2
	sharedSize   = 510
)

// lockScheme names how a database file's locks reach the operating system.
type lockScheme uint8

const (
	// schemePOSIX takes process-wide POSIX record locks, with a table keyed
	// by file identity that counts this process's shared locks and defers
	// closes while the process holds locks on the file, as native SQLite
	// does.
	schemePOSIX lockScheme = iota + 1
	// schemeOFD takes open file description locks (Linux), which belong to
	// one descriptor: each database file locks as a process of its own
	// would, with no in-process table and no deferred closes. They share
	// the lock space with POSIX locks, so other processes using either
	// kind see them.
	schemeOFD
)

// forcePOSIX makes files opened afterwards use schemePOSIX. Tests only.
var forcePOSIX atomic.Bool

// lockFault, when set, is the error every lock call (not unlock) on a
// database file returns instead of taking the lock. Tests only.
var lockFault atomic.Pointer[error]

// ofdProbe, set where the platform has OFD locks, reports whether the
// descriptor fd takes them.
var ofdProbe func(fd int) bool

// ofd holds the process's one answer from ofdProbe.
var ofd struct {
	once sync.Once
	ok   bool
}

// lockSchemeNow returns the scheme for a database file opened now with the
// descriptor fd. A file keeps the scheme it was opened with.
//
// The first file that may use OFD locks probes for them on its descriptor.
// If the kernel or the file system refuses them, the whole process uses
// schemePOSIX from then on: the two kinds conflict with each other even
// within one process, and closing any descriptor of a file drops the
// process's POSIX locks on it, so files of one identity must not mix them.
//
// Deciding per file system (st_dev) would also be safe, since files of one
// identity share a device. The whole-process decision fails closed: a file
// system that refuses OFD locks after the first one accepted them fails the
// lock with SQLITE_IOERR_LOCK rather than mixing the two kinds.
func lockSchemeNow(fd int) lockScheme {
	if forcePOSIX.Load() || ofdProbe == nil {
		return schemePOSIX
	}
	ofd.once.Do(func() { ofd.ok = ofdProbe(fd) })
	if ofd.ok {
		return schemeOFD
	}
	return schemePOSIX
}
