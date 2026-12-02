package rootvfstest

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"modernc.org/libc"
	lib "modernc.org/sqlite/lib"
)

// Call is one call of a default-VFS path method that named a watched file.
type Call struct {
	Method string // xOpen, xDelete, xAccess or xFullPathname
	Name   string // the name as SQLite passed or returned it
}

func (c Call) String() string { return c.Method + " " + c.Name }

// Tripwire records every call of the default VFS's xOpen, xDelete, xAccess and
// xFullPathname that names a file under its directories.
type Tripwire struct {
	dirs  []string // normalized forms of the watched directories
	calls []Call   // guarded by trip
}

// trip holds the registered tripwires. count mirrors len(active), so that the
// recording methods skip all work while nothing is watched.
var trip struct {
	sync.Mutex
	active map[*Tripwire]struct{}
	count  atomic.Int32
}

// The recording methods are installed into the default VFS once, during this
// package's initialization, and stay installed for the life of the process.
// The default VFS is a package variable of modernc's SQLite library, which
// SQLite reads without synchronization. Writing it only during initialization,
// before any test or other goroutine can use SQLite, is what keeps those reads
// free of data races. With no tripwire registered, the recording methods only
// forward to SQLite's own methods.
func init() {
	p, own := loadDefault()
	v := (*lib.Tsqlite3_vfs)(cptr(p))
	if load(v) != own {
		panic("rootvfstest: the default VFS methods changed during initialization")
	}
	methods{
		open:     fnptr[openFn](tripOpen),
		delete:   fnptr[deleteFn](tripDelete),
		access:   fnptr[accessFn](tripAccess),
		fullPath: fnptr[fullPathFn](tripFullPathname),
	}.store(v)
}

// InstallTripwire starts recording every default-VFS call for a name under
// the given directories, and stops when the test ends. Several tests may hold
// tripwires at once, in parallel. It never changes the default VFS itself: the
// recording methods are already installed when this package is linked into the
// test binary.
func InstallTripwire(t testing.TB, under ...string) *Tripwire {
	t.Helper()
	if len(under) == 0 {
		t.Fatal("rootvfstest: InstallTripwire needs at least one directory")
	}
	tw := &Tripwire{}
	for _, d := range under {
		forms, err := dirForms(d)
		if err != nil {
			t.Fatalf("rootvfstest: tripwire directory: %v", err)
		}
		tw.dirs = append(tw.dirs, forms...)
	}
	trip.Lock()
	if trip.active == nil {
		trip.active = map[*Tripwire]struct{}{}
	}
	trip.active[tw] = struct{}{}
	trip.count.Store(int32(len(trip.active)))
	trip.Unlock()
	t.Cleanup(func() {
		trip.Lock()
		defer trip.Unlock()
		delete(trip.active, tw)
		trip.count.Store(int32(len(trip.active)))
	})
	return tw
}

// Calls returns the calls recorded so far.
func (tw *Tripwire) Calls() []Call {
	trip.Lock()
	defer trip.Unlock()
	return append([]Call(nil), tw.calls...)
}

// Check fails t if the default VFS was called for any name under the
// tripwire's directories.
func (tw *Tripwire) Check(t testing.TB) {
	t.Helper()
	calls := tw.Calls()
	if len(calls) == 0 {
		return
	}
	const limit = 20
	var b strings.Builder
	for i, c := range calls {
		if i == limit {
			fmt.Fprintf(&b, "\n\t... and %d more", len(calls)-limit)
			break
		}
		fmt.Fprintf(&b, "\n\t%s", c)
	}
	t.Errorf("default VFS was called %d time(s) for names under the watched directories:%s", len(calls), b.String())
}

// record adds a call to every registered tripwire that watches name.
func record(method, name string) {
	if name == "" || trip.count.Load() == 0 {
		return
	}
	n, err := normalize(name)
	if err != nil {
		return
	}
	trip.Lock()
	defer trip.Unlock()
	for tw := range trip.active {
		if tw.watches(n) {
			tw.calls = append(tw.calls, Call{Method: method, Name: name})
		}
	}
}

// recordC is record for a name in C memory. It copies the name only while a
// tripwire is registered, so the recording methods cost next to nothing
// otherwise and native timings in TestCostReport stay native.
func recordC(method string, z uintptr) {
	if trip.count.Load() == 0 {
		return
	}
	record(method, libc.GoString(z))
}

// watches reports whether the normalized name n lies under a watched
// directory.
func (tw *Tripwire) watches(n string) bool {
	for _, d := range tw.dirs {
		if n == d || strings.HasPrefix(n, strings.TrimSuffix(d, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// dirForms returns the normalized forms of dir: as given and with its
// symbolic links resolved.
func dirForms(dir string) ([]string, error) {
	n, err := normalize(dir)
	if err != nil {
		return nil, err
	}
	forms := []string{n}
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		if rn, err := normalize(r); err == nil && rn != n {
			forms = append(forms, rn)
		}
	}
	return forms, nil
}

// fold is true where the default file systems ignore case.
var fold = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// normalize makes name absolute and clean, and folds case where the file
// system usually ignores it, so that the comparison errs towards recording.
func normalize(name string) (string, error) {
	if runtime.GOOS == "windows" {
		name = strings.ReplaceAll(name, "/", `\`)
		name = strings.TrimPrefix(name, `\\?\`)
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	if fold {
		abs = strings.ToLower(abs)
	}
	return abs, nil
}

// The recording methods. Each records the name and calls the default VFS's
// own method with the same arguments.

func tripOpen(tls *libc.TLS, pVfs, zName, pFile uintptr, flags int32, pOutFlags uintptr) int32 {
	recordC("xOpen", zName)
	_, m := loadDefault()
	return fn[openFn](m.open)(tls, pVfs, zName, pFile, flags, pOutFlags)
}

func tripDelete(tls *libc.TLS, pVfs, zName uintptr, syncDir int32) int32 {
	recordC("xDelete", zName)
	_, m := loadDefault()
	return fn[deleteFn](m.delete)(tls, pVfs, zName, syncDir)
}

func tripAccess(tls *libc.TLS, pVfs, zName uintptr, flags int32, pResOut uintptr) int32 {
	recordC("xAccess", zName)
	_, m := loadDefault()
	return fn[accessFn](m.access)(tls, pVfs, zName, flags, pResOut)
}

func tripFullPathname(tls *libc.TLS, pVfs, zName uintptr, nOut int32, zOut uintptr) int32 {
	if trip.count.Load() == 0 {
		_, m := loadDefault()
		return fn[fullPathFn](m.fullPath)(tls, pVfs, zName, nOut, zOut)
	}
	in := libc.GoString(zName)
	record("xFullPathname", in)
	_, m := loadDefault()
	rc := fn[fullPathFn](m.fullPath)(tls, pVfs, zName, nOut, zOut)
	if rc == lib.SQLITE_OK || rc == lib.SQLITE_OK_SYMLINK {
		if out := libc.GoString(zOut); out != in {
			record("xFullPathname", out)
		}
	}
	return rc
}
