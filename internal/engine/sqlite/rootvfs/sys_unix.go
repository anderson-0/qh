//go:build linux || darwin

package rootvfs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
	lib "modernc.org/sqlite/lib"
)

// osHandle is an open descriptor. Descriptors this package opens with openat
// are raw and closed with close(2). A temporary file is owned by the os.File
// that created it, which the files map keeps reachable.
type osHandle struct {
	fd int
	f  *os.File // owns fd when set
}

func (h osHandle) close() {
	if h.f != nil {
		h.f.Close()
		return
	}
	unix.Close(h.fd)
}

// readAt reads len(b) bytes at off, or fewer at the end of the file.
func (h osHandle) readAt(b []byte, off int64) (int, error) {
	n := 0
	for n < len(b) {
		m, err := unix.Pread(h.fd, b[n:], off+int64(n))
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return n, err
		}
		if m == 0 {
			break
		}
		n += m
	}
	return n, nil
}

// writeAt writes b at off. It stops at the first error or at a write that
// makes no progress.
func (h osHandle) writeAt(b []byte, off int64) (int, error) {
	n := 0
	for n < len(b) {
		m, err := unix.Pwrite(h.fd, b[n:], off+int64(n))
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return n, err
		}
		if m == 0 {
			break
		}
		n += m
	}
	return n, nil
}

func (h osHandle) truncate(size int64) error {
	for {
		err := unix.Ftruncate(h.fd, size)
		if err != unix.EINTR {
			return err
		}
	}
}

func (h osHandle) stat() (fileStat, error) {
	var st unix.Stat_t
	if err := unix.Fstat(h.fd, &st); err != nil {
		return fileStat{}, err
	}
	return toFileStat(&st), nil
}

// corruptFS reports errors that unixRead treats as a damaged file system.
func corruptFS(err error) bool {
	return errors.Is(err, unix.ERANGE) || errors.Is(err, unix.EIO) || errors.Is(err, unix.ENXIO)
}

// noSpace reports a full file system.
func noSpace(err error) bool { return errors.Is(err, unix.ENOSPC) }

// fdOf returns the descriptor of f without switching it to blocking mode,
// which File.Fd would do.
func fdOf(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd := -1
	if err := rc.Control(func(p uintptr) { fd = int(p) }); err != nil {
		return -1, err
	}
	return fd, nil
}

// openFlags turns SQLite's open flags into open(2) flags. Every open refuses
// a symlink as its last element, as the native unix VFS does, and never
// blocks on a FIFO.
func openFlags(flags int32) int {
	of := unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	if flags&lib.SQLITE_OPEN_READWRITE != 0 {
		of |= unix.O_RDWR
	} else {
		of |= unix.O_RDONLY
	}
	if flags&lib.SQLITE_OPEN_CREATE != 0 {
		of |= unix.O_CREAT
	}
	if flags&lib.SQLITE_OPEN_EXCLUSIVE != 0 {
		of |= unix.O_EXCL
	}
	return of
}

// openErrRC maps the error of an open of the last element to a result code.
// Special files that open(2) itself refuses (a directory opened for writing,
// a socket) are not regular files: SQLITE_PERM. Everything else, a symlink
// included, is SQLITE_CANTOPEN, as natively.
func openErrRC(err error) int32 {
	switch {
	case errors.Is(err, unix.EISDIR), errors.Is(err, unix.ENXIO), errors.Is(err, unix.EOPNOTSUPP):
		return lib.SQLITE_PERM
	}
	return lib.SQLITE_CANTOPEN
}

// dirErrRC maps the error of opening a file's directory through the root.
func dirErrRC(err error) int32 {
	if errors.Is(walkErr(err), errOutside) {
		return lib.SQLITE_AUTH
	}
	return lib.SQLITE_CANTOPEN
}

// isNewJournal reports an open that creates a journal or WAL file, whose
// directory SQLite syncs at the file's first xSync.
func isNewJournal(typ, flags int32) bool {
	if flags&lib.SQLITE_OPEN_CREATE == 0 {
		return false
	}
	switch typ {
	case lib.SQLITE_OPEN_MAIN_JOURNAL, lib.SQLITE_OPEN_WAL, lib.SQLITE_OPEN_SUPER_JOURNAL:
		return true
	}
	return false
}

// openFile opens rel, a name the generation accepts, through the directory
// that holds it, with SQLite's flags. It follows unixOpen: a read-write open
// that fails is retried read-only, and journals and WAL files get the
// database's permission bits and, when qh runs as root, its owner. The
// opened descriptor must then be a regular file with a single link, and a
// journal or WAL file must not be a database this process has open.
func (g *Gen) openFile(rel string, typ, flags int32) (*file, int32, int32) {
	dir, base := splitRel(rel)
	var (
		d       int
		release func()
		err     error
	)
	if typ == lib.SQLITE_OPEN_MAIN_DB {
		d, release, err = g.mainDir(dir)
	} else {
		d, release, err = g.dirFor(dir)
	}
	if err != nil {
		return nil, 0, dirErrRC(err)
	}
	defer release()

	// Journals and WAL files take the database's permission bits; 0 leaves
	// the bits alone.
	var mode uint32
	attrs := g.mainAttrs.Load()
	if attrs != nil && (typ == lib.SQLITE_OPEN_MAIN_JOURNAL || typ == lib.SQLITE_OPEN_WAL) {
		mode = attrs.perm
	}
	createMode := mode
	if createMode == 0 {
		createMode = 0o644
	}

	testHook(OpOpenFile, rel)
	fd, err := openAt(d, base, openFlags(flags), createMode)
	if err != nil {
		switch {
		case isNewJournal(typ, flags) && errors.Is(err, unix.EACCES) && !existsAt(d, base):
			return nil, 0, lib.SQLITE_READONLY_DIRECTORY
		case !errors.Is(err, unix.EISDIR) && flags&lib.SQLITE_OPEN_READWRITE != 0:
			flags = flags&^(lib.SQLITE_OPEN_READWRITE|lib.SQLITE_OPEN_CREATE) | lib.SQLITE_OPEN_READONLY
			testHook(OpOpenFile, rel)
			fd, err = openAt(d, base, openFlags(flags), createMode)
		}
	}
	if err != nil {
		return nil, 0, g.kindRC(openErrRC(err))
	}
	h := osHandle{fd: fd}
	st, err := h.stat()
	if err != nil {
		h.close()
		return nil, 0, lib.SQLITE_IOERR_FSTAT
	}
	if !kindOK(st) || (typ != lib.SQLITE_OPEN_MAIN_DB && dbOpen(st.id)) {
		if !shmDefer(h, st.id) {
			releaseFD(h, st.id)
		}
		return nil, 0, g.kindRC(lib.SQLITE_PERM)
	}
	if mode != 0 && st.size == 0 && st.perm != mode {
		unix.Fchmod(fd, mode)
	}
	if attrs != nil && (typ == lib.SQLITE_OPEN_MAIN_JOURNAL || typ == lib.SQLITE_OPEN_WAL) && os.Geteuid() == 0 {
		unix.Fchown(fd, int(attrs.uid), int(attrs.gid))
	}

	f := &file{g: g, h: h, typ: typ, rel: rel, id: st.id, ctrl: ctrlPSOW}
	if isNewJournal(typ, flags) {
		f.ctrl |= ctrlDirSync
	}
	if typ == lib.SQLITE_OPEN_MAIN_DB {
		g.mainAttrs.Store(&mainAttrs{perm: st.perm, uid: st.uid, gid: st.gid})
		f.db = true
		f.scheme = lockSchemeNow(fd)
		f.node = attachInode(st.id)
	}
	return f, flags, lib.SQLITE_OK
}

// openAt opens base in the directory d, never following a symlink as the
// last element and never blocking.
//
// On macOS, openat with O_CREAT relative to a directory descriptor fails
// with ENOENT when another open creates the same name at the same moment, as
// two connections opening a new -wal or -shm file do. The race is in the
// descriptor-relative lookup only: open(2), or openat with AT_FDCWD, of a
// full path does not race, and Linux was not seen to race either way. A
// read-write open that failed this way would fall back to read-only, so
// openAt retries it a few times. The retry is harmless where the race does
// not happen: an O_CREAT open in a directory that exists only fails with
// ENOENT if the directory itself was removed, and then every retry fails
// the same way.
func openAt(d int, base string, flags int, mode uint32) (int, error) {
	const createRetries = 8
	for tries := 0; ; {
		fd, err := unix.Openat(d, base, flags, mode)
		switch {
		case err == unix.EINTR:
			continue
		case err == unix.ENOENT && flags&unix.O_CREAT != 0 && tries < createRetries:
			tries++
			continue
		}
		return fd, err
	}
}

// existsAt reports whether base names an entry in the directory d.
func existsAt(d int, base string) bool {
	var st unix.Stat_t
	return unix.Fstatat(d, base, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
}

// unlink removes the entry rel with unlinkat on its directory. It removes a
// symlink itself, never its target, and never a directory.
func (g *Gen) unlink(rel string, syncDir bool) int32 {
	dir, base := splitRel(rel)
	d, release, err := g.dirFor(dir)
	if err != nil {
		if errors.Is(walkErr(err), errOutside) || errors.Is(err, unix.ENOENT) {
			return lib.SQLITE_IOERR_DELETE_NOENT
		}
		return lib.SQLITE_IOERR_DELETE
	}
	defer release()
	testHook(OpUnlink, rel)
	if err := unix.Unlinkat(d, base, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return lib.SQLITE_IOERR_DELETE_NOENT
		}
		return lib.SQLITE_IOERR_DELETE
	}
	if syncDir {
		testHook(OpDirSync, dir)
		if err := syncFile(osHandle{fd: d}, false, false); err != nil {
			return lib.SQLITE_IOERR_DIR_FSYNC
		}
	}
	return lib.SQLITE_OK
}

// openDescriptors lists the descriptors this package holds: open files,
// held parents, deferred closes and -shm files.
func openDescriptors() []uintptr {
	var out []uintptr
	handleMu.RLock()
	for _, f := range files {
		out = append(out, uintptr(f.h.fd))
	}
	for _, g := range gens {
		if p := g.parent.Load(); p != nil {
			out = append(out, uintptr(p.fd))
		}
	}
	handleMu.RUnlock()
	inodes.Lock()
	for _, n := range inodes.m {
		n.mu.Lock()
		for _, h := range n.pending {
			out = append(out, uintptr(h.fd))
		}
		n.mu.Unlock()
	}
	inodes.Unlock()
	return append(out, shmDescriptors()...)
}
