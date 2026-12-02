//go:build darwin

package rootvfs

import "golang.org/x/sys/unix"

// syncFile syncs h as full_fsync does on macOS: F_FULLFSYNC only when SQLite
// asks for a full sync (PRAGMA fullfsync), falling back to fsync if the file
// system refuses it, and fsync otherwise. File.Sync is not used, because it
// always tries F_FULLFSYNC first.
func syncFile(h osHandle, full, dataOnly bool) error {
	if full {
		traceSync("fullfsync")
		if _, err := unix.FcntlInt(uintptr(h.fd), unix.F_FULLFSYNC, 0); err == nil {
			return nil
		}
	}
	traceSync("fsync")
	return unix.Fsync(h.fd)
}
