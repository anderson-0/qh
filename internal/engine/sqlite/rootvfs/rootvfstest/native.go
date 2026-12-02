// Package rootvfstest holds test support for the rootvfs package and the
// packages that use it: a tripwire on SQLite's default VFS, outside sentinels,
// a helper process that opens databases with the default VFS, and direct calls
// to the default VFS's path methods.
//
// It never imports rootvfs, so the internal tests of rootvfs can use it.
package rootvfstest

import (
	"sync"
	"sync/atomic"
	"unsafe"

	"modernc.org/libc"
	lib "modernc.org/sqlite/lib"
)

// cptr returns p as an unsafe.Pointer. p is either libc memory (C strings and
// TLS buffers), which is outside the Go heap, or the address of the default
// VFS, an element of a package variable in modernc's SQLite library. The
// collector never moves or frees either. Reading the uintptr's storage,
// instead of converting it, keeps go vet's unsafeptr check meaningful for the
// rest of the package.
func cptr(p uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&p)) }

// Signatures of the default VFS's path methods.
type (
	openFn     = func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32
	deleteFn   = func(*libc.TLS, uintptr, uintptr, int32) int32
	accessFn   = func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32
	fullPathFn = accessFn
)

// fnptr returns the C-callable form of a top-level Go function, as modernc's
// own vfs package builds it. A top-level function's value is static, so the
// address stays valid for the life of the process.
func fnptr[F openFn | deleteFn | accessFn](f F) uintptr {
	return *(*uintptr)(unsafe.Pointer(&f))
}

// fn returns the function stored at the C function pointer p.
func fn[F openFn | deleteFn | accessFn](p uintptr) F {
	return *(*F)(unsafe.Pointer(&p))
}

// methods are the default VFS's path methods.
type methods struct{ open, delete, access, fullPath uintptr }

// load reads the path methods of v.
func load(v *lib.Tsqlite3_vfs) methods {
	return methods{
		open:     atomic.LoadUintptr(&v.FxOpen),
		delete:   atomic.LoadUintptr(&v.FxDelete),
		access:   atomic.LoadUintptr(&v.FxAccess),
		fullPath: atomic.LoadUintptr(&v.FxFullPathname),
	}
}

// store writes m into v.
func (m methods) store(v *lib.Tsqlite3_vfs) {
	atomic.StoreUintptr(&v.FxOpen, m.open)
	atomic.StoreUintptr(&v.FxDelete, m.delete)
	atomic.StoreUintptr(&v.FxAccess, m.access)
	atomic.StoreUintptr(&v.FxFullPathname, m.fullPath)
}

var (
	defaultOnce    sync.Once
	defaultVFS     uintptr // the default sqlite3_vfs
	defaultName    string
	defaultMxPath  int32
	defaultMethods methods // as SQLite installed them, before the recording methods
)

// loadDefault returns the default VFS and its own path methods. The methods
// are read once, during initialization, before the recording methods replace
// them.
func loadDefault() (uintptr, methods) {
	defaultOnce.Do(func() {
		tls := libc.NewTLS()
		defer tls.Close()
		p := lib.Xsqlite3_vfs_find(tls, 0)
		if p == 0 {
			panic("rootvfstest: SQLite has no default VFS")
		}
		v := (*lib.Tsqlite3_vfs)(cptr(p))
		defaultVFS = p
		defaultName = libc.GoString(v.FzName)
		defaultMxPath = v.FmxPathname
		defaultMethods = load(v)
	})
	return defaultVFS, defaultMethods
}

// DefaultVFSName returns the name of SQLite's default VFS: "unix" or "win32".
func DefaultVFSName() string {
	loadDefault()
	return defaultName
}

// cstring copies s into libc memory. The caller frees it with libc.Xfree.
func cstring(s string) uintptr {
	p, err := libc.CString(s)
	if err != nil {
		panic(err)
	}
	return p
}

// NativeAccessFunc returns the default VFS and its own xAccess, the method
// SQLite installed before the recording methods, for benchmarks that call it
// directly.
func NativeAccessFunc() (pVfs uintptr, access func(tls *libc.TLS, pVfs, zName uintptr, flags int32, pResOut uintptr) int32) {
	p, m := loadDefault()
	return p, fn[accessFn](m.access)
}

// NativeAccess calls the default VFS's own xAccess for name with flags, one of
// SQLite's SQLITE_ACCESS_* values. It returns the answer and the result code.
func NativeAccess(name string, flags int32) (res, rc int32) {
	p, m := loadDefault()
	tls := libc.NewTLS()
	defer tls.Close()
	z := cstring(name)
	defer libc.Xfree(tls, z)
	out := tls.Alloc(4)
	defer tls.Free(4)
	*(*int32)(cptr(out)) = 0
	rc = fn[accessFn](m.access)(tls, p, z, flags, out)
	return *(*int32)(cptr(out)), rc
}

// NativeDelete calls the default VFS's own xDelete for name and returns the
// result code. syncDir asks it to sync the directory afterwards.
func NativeDelete(name string, syncDir bool) int32 {
	p, m := loadDefault()
	tls := libc.NewTLS()
	defer tls.Close()
	z := cstring(name)
	defer libc.Xfree(tls, z)
	var dirSync int32
	if syncDir {
		dirSync = 1
	}
	return fn[deleteFn](m.delete)(tls, p, z, dirSync)
}

// NativeFullPathname calls the default VFS's own xFullPathname for name, with
// a buffer of mxPathname+1 bytes as SQLite gives it. It returns the full name
// and the result code, which is SQLITE_OK_SYMLINK (512) when a link was
// followed.
func NativeFullPathname(name string) (string, int32) {
	p, m := loadDefault()
	tls := libc.NewTLS()
	defer tls.Close()
	z := cstring(name)
	defer libc.Xfree(tls, z)
	n := int(defaultMxPath) + 1
	out := tls.Alloc(n)
	defer tls.Free(n)
	*(*byte)(cptr(out)) = 0
	rc := fn[fullPathFn](m.fullPath)(tls, p, z, int32(n), out)
	if rc != lib.SQLITE_OK && rc != lib.SQLITE_OK_SYMLINK {
		return "", rc
	}
	return libc.GoString(out), rc
}
