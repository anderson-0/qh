package rootvfs

// SetLockSchemeForTest makes files opened afterwards use the POSIX lock
// scheme when posix is true, even where the platform has a better one: on
// Linux, the fallback instead of OFD locks. Tests only. Platforms without a
// choice of scheme ignore it.
func SetLockSchemeForTest(posix bool) { forcePOSIX.Store(posix) }

// OpenDescriptors lists the descriptors this package holds open: open files,
// shared-memory files, deferred closes and held parent directories. Tests
// only.
func OpenDescriptors() []uintptr { return openDescriptors() }

// SetLockFaultForTest makes every lock call on a database file fail with err
// instead of taking the lock, as a file system that refuses locks would.
// Unlocks still work. nil (the default) turns it off. Tests only; it has no
// effect where the VFS takes no POSIX or OFD locks.
func SetLockFaultForTest(err error) {
	if err == nil {
		lockFault.Store(nil)
		return
	}
	lockFault.Store(&err)
}
