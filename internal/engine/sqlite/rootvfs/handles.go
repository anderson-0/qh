package rootvfs

import (
	"sync"
	"sync/atomic"
)

// SQLite's structs carry integer handles instead of Go pointers: pAppData in
// each sqlite3_vfs holds its generation's handle, and each cfile holds its
// file's handle. These maps keep the Go state behind a handle reachable, so
// no finalizer closes an os.Root or os.File while SQLite can still call back
// with that handle.
var (
	handleMu   sync.RWMutex
	gens       = map[uintptr]*Gen{}
	files      = map[uintptr]*file{}
	lastHandle atomic.Uintptr
)

// newHandleLocked returns a handle that is not 0 and not in use. The caller
// holds handleMu for writing.
func newHandleLocked() uintptr {
	for {
		h := lastHandle.Add(1)
		if h == 0 {
			continue
		}
		if _, ok := gens[h]; ok {
			continue
		}
		if _, ok := files[h]; ok {
			continue
		}
		return h
	}
}

// addGen stores g under a new handle and sets g.handle. Both happen under
// the lock, so no reader of the map sees g without its handle.
func addGen(g *Gen) {
	handleMu.Lock()
	defer handleMu.Unlock()
	h := newHandleLocked()
	g.handle = h
	gens[h] = g
}

// genByHandle returns the generation with handle h, or nil.
func genByHandle(h uintptr) *Gen {
	handleMu.RLock()
	defer handleMu.RUnlock()
	return gens[h]
}

// dropGen forgets the generation with handle h.
func dropGen(h uintptr) {
	handleMu.Lock()
	defer handleMu.Unlock()
	delete(gens, h)
}

// addFile stores f under a new handle, counts it as open in its generation
// and returns the handle.
func addFile(f *file) uintptr {
	handleMu.Lock()
	defer handleMu.Unlock()
	h := newHandleLocked()
	files[h] = f
	f.g.openFiles.Add(1)
	return h
}

// fileByHandle returns the open file with handle h, or nil.
func fileByHandle(h uintptr) *file {
	handleMu.RLock()
	defer handleMu.RUnlock()
	return files[h]
}

// dropFile forgets the file with handle h and counts it as closed in its
// generation. It returns the file, or nil if h was not in use.
//
// dropFile must be the last thing ioClose does with the file and its
// generation: once openFiles reaches 0, teardown may start at once and close
// the root, unregister the VFS and free its memory.
func dropFile(h uintptr) *file {
	handleMu.Lock()
	defer handleMu.Unlock()
	f := files[h]
	if f == nil {
		return nil
	}
	delete(files, h)
	f.g.openFiles.Add(-1)
	return f
}
