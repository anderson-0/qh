//go:build darwin

package rootvfs

import "golang.org/x/sys/unix"

// shmCmds returns the fcntl commands that set and test a -shm node's locks:
// POSIX record locks, the only scheme on macOS.
func shmCmds(lockScheme) (set, get int) {
	return unix.F_SETLK, unix.F_GETLK
}
