//go:build unix

package rootvfstest

import (
	"os"

	"golang.org/x/sys/unix"
)

// probe asks the kernel, with F_GETLK, which lock another process holds on
// each range of the file at path. It takes no lock itself.
func probe(path string, ranges []LockRange) ([]string, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if f, err = os.Open(path); err != nil {
			return nil, err
		}
	}
	defer f.Close()
	marks := make([]string, len(ranges))
	for i, r := range ranges {
		lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: r.Start, Len: r.Len}
		if err := unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lk); err != nil {
			return nil, err
		}
		switch lk.Type {
		case unix.F_UNLCK:
			marks[i] = "-"
		case unix.F_RDLCK:
			marks[i] = "R"
		default:
			marks[i] = "W"
		}
	}
	return marks, nil
}
