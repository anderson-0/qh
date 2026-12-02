//go:build linux

package rootvfs

import "golang.org/x/sys/unix"

// shmCmds returns the fcntl commands that set and test a -shm node's locks:
// POSIX record locks under schemePOSIX, and open file description locks
// under the other Linux scheme. Both kinds conflict with each other, so a
// native process sees either.
func shmCmds(s lockScheme) (set, get int) {
	if s == schemePOSIX {
		return unix.F_SETLK, unix.F_GETLK
	}
	return unix.F_OFD_SETLK, unix.F_OFD_GETLK
}
