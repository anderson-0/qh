//go:build darwin

package rootvfs

// lockTo, unlockTo, reservedHeld and closeDB serve a database file's locks.
// macOS has POSIX record locks only.

func (f *file) lockTo(level int32) int32    { return f.posixLock(level) }
func (f *file) unlockTo(level int32) int32  { return f.posixUnlock(level) }
func (f *file) reservedHeld() (bool, int32) { return f.posixCheckReserved() }
func (f *file) closeDB()                    { f.closeLocked() }
