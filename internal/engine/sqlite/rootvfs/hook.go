package rootvfs

import "sync/atomic"

// Op names a root operation for the test hook.
type Op string

const (
	OpOpenFile    Op = "openfile"
	OpStat        Op = "stat"
	OpLstat       Op = "lstat"
	OpReadlink    Op = "readlink"
	OpOpenParent  Op = "openparent"
	OpUnlink      Op = "unlink"
	OpDirSync     Op = "dirsync"
	OpShmOpen     Op = "shmopen"
	OpShmMap      Op = "shmmap"
	OpFullPathEnd Op = "fullpathname-end"
	OpConnect     Op = "connect"
)

// hookFn is the installed test hook, nil in production.
var hookFn atomic.Pointer[func(op Op, name string)]

// SetTestHook installs f, called just before each root operation with the
// root-relative name. Tests only; nil (the default) disables it.
func SetTestHook(f func(op Op, name string)) {
	if f == nil {
		hookFn.Store(nil)
		return
	}
	hookFn.Store(&f)
}

// testHook calls the installed test hook, if any.
func testHook(op Op, name string) {
	if f := hookFn.Load(); f != nil {
		(*f)(op, name)
	}
}
