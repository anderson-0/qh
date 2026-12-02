//go:build linux || darwin

package rootvfs

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// fileID is a file's identity: its device and inode numbers.
type fileID struct {
	dev, ino uint64
}

// fileStat is what this package needs from fstat and fstatat.
type fileStat struct {
	typ     uint32 // the S_IFMT bits
	perm    uint32 // the permission bits
	nlink   uint64
	size    int64
	blksize int64
	uid     uint32
	gid     uint32
	id      fileID
}

// toFileStat converts the result of fstat or fstatat.
func toFileStat(st *unix.Stat_t) fileStat {
	return newFileStat(uint32(st.Mode), uint64(st.Nlink), st.Size, int64(st.Blksize), st.Uid, st.Gid, uint64(st.Dev), st.Ino)
}

// sysFileStat converts the stat result that os.Root.Stat carries.
func sysFileStat(st *syscall.Stat_t) fileStat {
	return newFileStat(uint32(st.Mode), uint64(st.Nlink), st.Size, int64(st.Blksize), st.Uid, st.Gid, uint64(st.Dev), uint64(st.Ino))
}

func newFileStat(mode uint32, nlink uint64, size, blksize int64, uid, gid uint32, dev, ino uint64) fileStat {
	return fileStat{
		typ:     mode & unix.S_IFMT,
		perm:    mode & 0o777,
		nlink:   nlink,
		size:    size,
		blksize: blksize,
		uid:     uid,
		gid:     gid,
		id:      fileID{dev: dev, ino: ino},
	}
}

func (s fileStat) regular() bool { return s.typ == unix.S_IFREG }
func (s fileStat) symlink() bool { return s.typ == unix.S_IFLNK }

// kindOK reports whether an opened file may serve as a database, journal or
// WAL file: a regular file with exactly one link. The check runs on the
// opened descriptor, never on a name.
func kindOK(s fileStat) bool {
	return s.regular() && s.nlink == 1
}
