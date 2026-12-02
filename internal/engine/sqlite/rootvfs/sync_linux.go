//go:build linux

package rootvfs

import "golang.org/x/sys/unix"

// syncFile syncs h with fsync, as the pinned native build does on Linux: it
// has no fdatasync and no F_FULLFSYNC, so full and dataOnly change nothing.
func syncFile(h osHandle, full, dataOnly bool) error {
	traceSync("fsync")
	return unix.Fsync(h.fd)
}
