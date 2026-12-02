//go:build linux || darwin

package rootvfs

import (
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
	lib "modernc.org/sqlite/lib"
)

// WAL shared memory, ported from the native unix VFS (unixOpenSharedMemory,
// unixLockSharedMemory, unixShmMap, unixShmLock, unixShmSystemLock,
// unixShmBarrier, unixShmUnmap and unixShmPurge).
//
// Each database identity has one process-wide node, as natively: one -shm
// descriptor, the regions mapped from it, and the in-process state of the
// lock slots. Every connection of this process that opens the database
// shares the node. Other processes see the node's locks on its descriptor:
// POSIX record locks under schemePOSIX, and open file description locks
// under the Linux scheme, which conflict with POSIX locks.
//
// The -shm file is opened through the generation of the connection that
// opens it first, with the same rules as the database's journal and WAL
// file: the name derives from the database's own name, the open never
// follows a symlink as the last element and never blocks, and the opened
// file must be a regular file with a single link that is not a database
// this process has open. Its regions are mmap memory, never Go memory.
//
// readonly_shm is not read: qh never passes it, so the file is opened
// read-write when it can be and read-only otherwise.

const (
	shmSuffix = "-shm"
	// shmPage is the step at which unixShmMap extends the file: one byte is
	// written at the end of each page.
	shmPage = 4096
)

// shmNode is the process-wide state of one database's -shm file. It holds
// no generation: once its descriptor is open, path operations (the delete at
// the last unmap) go through the generation of the connection that asks.
type shmNode struct {
	id     fileID     // the database's identity, the key in shmNodes
	scheme lockScheme // how its locks reach other processes
	nRef   int        // connections attached; guarded by shmNodes

	shmID   fileID     // the -shm file's own identity
	pending []osHandle // other descriptors of the -shm file, closed with it; guarded by shmNodes

	mu       sync.Mutex // guards the fields below, as pShmMutex does natively
	h        osHandle
	readOnly bool  // opened read-only: mapped read-only, and xShmMap returns SQLITE_READONLY
	unlocked bool  // read-only, and no process held the dead-man switch; checked again at each map
	szRegion int32 // the region size SQLite asks for
	regions  []uintptr
	maps     [][]byte // the mappings behind regions, for munmap
	slots    shmSlots
}

// shmConn is one database file's attachment to its node.
type shmConn struct {
	node *shmNode
	held shmHeld
}

// shmNodes maps database identities to their nodes. Lock order: shmNodes,
// then a node's mu.
var shmNodes = struct {
	sync.Mutex
	m map[fileID]*shmNode
}{m: map[fileID]*shmNode{}}

// shmRegionsPerMap returns how many regions of 32 KiB one mapping covers:
// one, or more when the system page is larger.
func shmRegionsPerMap() int {
	const shmsz = 32 * 1024
	if pg := os.Getpagesize(); pg > shmsz {
		return pg / shmsz
	}
	return 1
}

// xShmMap returns the address of region iRegion of the database's -shm file,
// size bytes long, opening and mapping the file as needed. A region the file
// does not hold yet is added when extend is set, and is 0 otherwise. A file
// opened read-only maps read-only and returns SQLITE_READONLY.
func (f *file) xShmMap(region, size int32, extend bool) (uintptr, int32) {
	if !f.db {
		return 0, lib.SQLITE_IOERR_SHMOPEN
	}
	if f.shm == nil {
		if rc := f.shmAttach(); rc != lib.SQLITE_OK {
			return 0, rc
		}
	}
	n := f.shm.node
	n.mu.Lock()
	defer n.mu.Unlock()
	rc := n.mapRegions(f.rel+shmSuffix, region, size, extend)
	var p uintptr
	if int(region) < len(n.regions) {
		p = n.regions[region]
	}
	if n.readOnly && rc == lib.SQLITE_OK {
		rc = lib.SQLITE_READONLY
	}
	return p, rc
}

// shmAttach attaches f to its database's node, opening the node if this
// process has none, as unixOpenSharedMemory does. A read-only -shm file that
// no process has initialized attaches with SQLITE_READONLY_CANTINIT, and
// SQLite then reads the WAL without it.
func (f *file) shmAttach() int32 {
	shmNodes.Lock()
	defer shmNodes.Unlock()
	rc := int32(lib.SQLITE_OK)
	n := shmNodes.m[f.id]
	if n == nil {
		n = &shmNode{id: f.id, scheme: f.scheme}
		rc = n.open(f)
		if rc != lib.SQLITE_OK && rc != lib.SQLITE_READONLY_CANTINIT {
			return rc
		}
		shmNodes.m[f.id] = n
	}
	n.nRef++
	f.shm = &shmConn{node: n}
	return rc
}

// open opens the -shm file of f's database through f's generation and takes
// the dead-man switch. On failure it closes what it opened.
func (n *shmNode) open(f *file) int32 {
	st, err := f.h.stat()
	if err != nil {
		return lib.SQLITE_IOERR_FSTAT
	}
	rel := f.rel + shmSuffix
	dir, base := splitRel(rel)
	testHook(OpShmOpen, rel)
	d, release, err := f.g.dirFor(dir)
	if err != nil {
		return dirErrRC(err)
	}
	defer release()
	const of = unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := openAt(d, base, unix.O_RDWR|unix.O_CREAT|of, st.perm)
	if err != nil {
		if fd, err = openAt(d, base, unix.O_RDONLY|of, st.perm); err != nil {
			return f.g.kindRC(openErrRC(err))
		}
		n.readOnly = true
	}
	h := osHandle{fd: fd}
	sst, err := h.stat()
	if err != nil {
		h.close()
		return lib.SQLITE_IOERR_FSTAT
	}
	if !kindOK(sst) || dbOpen(sst.id) {
		if !shmDeferLocked(h, sst.id) {
			releaseFD(h, sst.id)
		}
		return f.g.kindRC(lib.SQLITE_PERM)
	}
	// As robust_open and robustFchown do: a new file gets the database's
	// permission bits whatever the umask, and its owner when qh runs as
	// root.
	if st.perm != 0 && sst.size == 0 && sst.perm != st.perm {
		unix.Fchmod(fd, st.perm)
	}
	if os.Geteuid() == 0 {
		unix.Fchown(fd, int(st.uid), int(st.gid))
	}
	n.h, n.shmID = h, sst.id
	rc := n.lockDMS()
	if rc != lib.SQLITE_OK && rc != lib.SQLITE_READONLY_CANTINIT {
		n.close()
	}
	return rc
}

// lockDMS takes the dead-man switch shared, as unixLockSharedMemory does. If
// no other process holds it, this process is the first to open the file: it
// takes the switch exclusively and truncates the file, so stale contents
// are never used. A file opened read-only cannot be truncated: it is marked
// unlocked and SQLITE_READONLY_CANTINIT is returned. A switch held
// exclusively elsewhere is SQLITE_BUSY.
func (n *shmNode) lockDMS() int32 {
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: shmDMS, Len: 1}
	_, get := shmCmds(n.scheme)
	if err := unix.FcntlFlock(uintptr(n.h.fd), get, &lk); err != nil {
		return lib.SQLITE_IOERR_LOCK
	}
	rc := int32(lib.SQLITE_OK)
	switch lk.Type {
	case unix.F_UNLCK:
		if n.readOnly {
			n.unlocked = true
			return lib.SQLITE_READONLY_CANTINIT
		}
		rc = n.sysLock(shmWrite, shmNLock, 1)
		// Truncated to 3 bytes rather than 0, as natively: less than the
		// header, and recognizable when debugging.
		if rc == lib.SQLITE_OK && n.h.truncate(3) != nil {
			rc = lib.SQLITE_IOERR_SHMOPEN
		}
	case unix.F_WRLCK:
		rc = lib.SQLITE_BUSY
	}
	if rc == lib.SQLITE_OK {
		rc = n.sysLock(shmRead, shmNLock, 1)
	}
	return rc
}

// sysLock applies one lock to bytes shmBase+ofst to shmBase+ofst+n of the
// file, as unixShmSystemLock does: any failure is SQLITE_BUSY. ofst
// shmNLock is the dead-man switch.
func (n *shmNode) sysLock(typ shmLockType, ofst, cnt int32) int32 {
	t := int16(unix.F_UNLCK)
	switch typ {
	case shmRead:
		t = unix.F_RDLCK
	case shmWrite:
		t = unix.F_WRLCK
	}
	lk := unix.Flock_t{Type: t, Whence: io.SeekStart, Start: int64(shmBase + ofst), Len: int64(cnt)}
	set, _ := shmCmds(n.scheme)
	if err := unix.FcntlFlock(uintptr(n.h.fd), set, &lk); err != nil {
		return lib.SQLITE_BUSY
	}
	return lib.SQLITE_OK
}

// mapRegions maps the regions up to and including region, as unixShmMap
// does: whole mappings of shmRegionsPerMap regions each, extending the file
// first when extend is set and the file is shorter. rel is the -shm file's
// root-relative name, for the test hook. The caller holds n.mu.
func (n *shmNode) mapRegions(rel string, region, size int32, extend bool) int32 {
	if n.unlocked {
		if rc := n.lockDMS(); rc != lib.SQLITE_OK {
			return rc
		}
		n.unlocked = false
	}
	perMap := shmRegionsPerMap()
	want := (int(region) + perMap) / perMap * perMap
	if len(n.regions) >= want {
		return lib.SQLITE_OK
	}
	n.szRegion = size
	testHook(OpShmMap, rel)
	st, err := n.h.stat()
	if err != nil {
		return lib.SQLITE_IOERR_SHMSIZE
	}
	nByte := int64(want) * int64(size)
	if st.size < nByte {
		if !extend {
			return lib.SQLITE_OK
		}
		// Write the last byte of each new page.
		for pg := st.size / shmPage; pg < nByte/shmPage; pg++ {
			if m, _ := n.h.writeAt([]byte{0}, pg*shmPage+shmPage-1); m != 1 {
				return lib.SQLITE_IOERR_SHMSIZE
			}
		}
	}
	prot := unix.PROT_READ | unix.PROT_WRITE
	if n.readOnly {
		prot = unix.PROT_READ
	}
	for len(n.regions) < want {
		b, err := unix.Mmap(n.h.fd, int64(size)*int64(len(n.regions)), int(size)*perMap, prot, unix.MAP_SHARED)
		if err != nil {
			return lib.SQLITE_IOERR_SHMMAP
		}
		n.maps = append(n.maps, b)
		base := mmapAddr(b)
		for i := range perMap {
			n.regions = append(n.regions, base+uintptr(i)*uintptr(size))
		}
	}
	return lib.SQLITE_OK
}

// close unmaps the node's regions and closes its descriptor, which releases
// its locks, and the descriptors whose close waited for it. The caller holds
// shmNodes.
func (n *shmNode) close() {
	for _, b := range n.maps {
		unix.Munmap(b)
	}
	n.maps, n.regions = nil, nil
	n.h.close()
	for _, h := range n.pending {
		h.close()
	}
	n.pending = nil
}

// shmDefer keeps h, a refused descriptor of a file with identity id, open
// while id is the -shm file of a node, and reports whether it did. Closing
// any descriptor of a file drops the process's POSIX locks on it, so a name
// linked to a live -shm file must not release that node's locks; h closes
// with the node instead. Native SQLite has no such guard.
func shmDefer(h osHandle, id fileID) bool {
	shmNodes.Lock()
	defer shmNodes.Unlock()
	return shmDeferLocked(h, id)
}

// shmDeferLocked is shmDefer for a caller that holds shmNodes.
func shmDeferLocked(h osHandle, id fileID) bool {
	for _, n := range shmNodes.m {
		if n.shmID == id {
			n.pending = append(n.pending, h)
			return true
		}
	}
	return false
}

// xShmLock locks or unlocks lock slots [ofst, ofst+n) for f's connection.
func (f *file) xShmLock(ofst, n, flags int32) int32 {
	c := f.shm
	if c == nil {
		return lib.SQLITE_IOERR_SHMLOCK
	}
	node := c.node
	node.mu.Lock()
	defer node.mu.Unlock()
	return node.slots.lock(&c.held, ofst, n, flags, node)
}

// xShmBarrier is a full memory barrier between connections that share the
// mapped memory: it takes and releases the node's mutex, as native takes and
// releases a mutex.
func (f *file) xShmBarrier() {
	if c := f.shm; c != nil {
		c.node.mu.Lock()
		c.node.mu.Unlock()
		return
	}
	shmNodes.Lock()
	shmNodes.Unlock()
}

// xShmUnmap detaches f from its node. The last connection of this process
// unmaps the regions and closes the descriptor, and first deletes the -shm
// file, through f's generation, when del is set. As natively, SQLite has
// released the connection's lock slots before.
func (f *file) xShmUnmap(del bool) int32 {
	c := f.shm
	if c == nil {
		return lib.SQLITE_OK
	}
	f.shm = nil
	n := c.node
	shmNodes.Lock()
	defer shmNodes.Unlock()
	n.nRef--
	if n.nRef > 0 {
		return lib.SQLITE_OK
	}
	if del {
		f.g.unlink(f.rel+shmSuffix, false)
	}
	n.close()
	delete(shmNodes.m, n.id)
	return lib.SQLITE_OK
}

// shmDescriptors lists the -shm descriptors this package holds, deferred
// closes included.
func shmDescriptors() []uintptr {
	shmNodes.Lock()
	defer shmNodes.Unlock()
	var out []uintptr
	for _, n := range shmNodes.m {
		out = append(out, uintptr(n.h.fd))
		for _, h := range n.pending {
			out = append(out, uintptr(h.fd))
		}
	}
	return out
}
