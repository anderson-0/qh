//go:build windows

package rootvfstest

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// probe tests each range of the file at path with LockFileEx and
// LOCKFILE_FAIL_IMMEDIATELY: an exclusive lock that succeeds means no lock,
// a shared lock that succeeds means a read lock, and otherwise a write lock.
// Each lock taken is released at once.
func probe(path string, ranges []LockRange) ([]string, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if f, err = os.Open(path); err != nil {
			return nil, err
		}
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	try := func(r LockRange, flags uint32) (bool, error) {
		ol := windows.Overlapped{Offset: uint32(r.Start), OffsetHigh: uint32(r.Start >> 32)}
		err := windows.LockFileEx(h, flags|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, uint32(r.Len), uint32(r.Len>>32), &ol)
		switch {
		case err == nil:
			ol = windows.Overlapped{Offset: uint32(r.Start), OffsetHigh: uint32(r.Start >> 32)}
			return true, windows.UnlockFileEx(h, 0, uint32(r.Len), uint32(r.Len>>32), &ol)
		case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
			return false, nil
		default:
			return false, err
		}
	}
	marks := make([]string, len(ranges))
	for i, r := range ranges {
		free, err := try(r, windows.LOCKFILE_EXCLUSIVE_LOCK)
		if err != nil {
			return nil, err
		}
		if free {
			marks[i] = "-"
			continue
		}
		shared, err := try(r, 0)
		if err != nil {
			return nil, err
		}
		if shared {
			marks[i] = "R"
		} else {
			marks[i] = "W"
		}
	}
	return marks, nil
}
