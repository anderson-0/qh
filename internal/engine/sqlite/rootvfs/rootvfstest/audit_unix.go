//go:build linux || darwin

package rootvfstest

import (
	"bytes"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// fGetPath is F_GETPATH on macOS: fcntl writes the descriptor's path into a
// buffer of MAXPATHLEN bytes.
const (
	fGetPath   = 50
	maxPathLen = 1024
)

// fdPath returns the path of the file open on descriptor fd: from
// /proc/self/fd on Linux, without the " (deleted)" mark of an unlinked file,
// and from F_GETPATH on macOS.
func fdPath(fd uintptr) (string, error) {
	if runtime.GOOS == "linux" {
		p, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10))
		if err != nil {
			return "", err
		}
		return strings.TrimSuffix(p, " (deleted)"), nil
	}
	buf := make([]byte, maxPathLen)
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, fGetPath, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return "", errno
	}
	if i := bytes.IndexByte(buf, 0); i >= 0 {
		buf = buf[:i]
	}
	return string(buf), nil
}
