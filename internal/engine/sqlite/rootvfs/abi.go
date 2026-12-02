package rootvfs

import (
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"modernc.org/libc"
	lib "modernc.org/sqlite/lib"
)

// This file holds everything that touches C memory: the SQLite structs, the
// function pointers SQLite calls, and every conversion of a C address.

// cptr returns p, the address of libc or mmap memory, as an unsafe.Pointer.
// That memory is outside the Go heap, so the collector never moves or frees
// it, and holding its address as a uintptr is safe. unsafe.Add, unlike a
// conversion, leaves go vet's unsafeptr check meaningful for the rest of the
// package, and under -race checkptr still fails if p points into the Go heap.
func cptr(p uintptr) unsafe.Pointer { return unsafe.Add(nil, p) }

// callback lists the C signatures of the SQLite methods this package
// implements.
type callback interface {
	~func(*libc.TLS, uintptr) |
		~func(*libc.TLS, uintptr) int32 |
		~func(*libc.TLS, uintptr, int32) int32 |
		~func(*libc.TLS, uintptr, int64) int32 |
		~func(*libc.TLS, uintptr, uintptr) int32 |
		~func(*libc.TLS, uintptr, uintptr) uintptr |
		~func(*libc.TLS, uintptr, uintptr) |
		~func(*libc.TLS, uintptr, int32, uintptr) int32 |
		~func(*libc.TLS, uintptr, int32, uintptr) |
		~func(*libc.TLS, uintptr, int32, int32, int32) int32 |
		~func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32 |
		~func(*libc.TLS, uintptr, uintptr, int32) int32 |
		~func(*libc.TLS, uintptr, uintptr, int32, int64) int32 |
		~func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32 |
		~func(*libc.TLS, uintptr, uintptr, uintptr) uintptr |
		~func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32
}

// fp returns the C-callable form of a top-level Go function, as modernc's own
// vfs package builds it: the address of the function value. A top-level
// function's value is static, so the address stays valid. A closure's would
// not, which is why every callback here is a top-level function. Each call
// site converts the function to the exact C signature of its slot, so the
// compiler checks the match.
func fp[F callback](f F) uintptr { return *(*uintptr)(unsafe.Pointer(&f)) }

// cfile is the sqlite3_file SQLite allocates for each open (szOsFile). It
// carries only an integer handle.
type cfile struct {
	pMethods uintptr // NULL when xOpen refuses
	handle   uintptr
}

// Layout assertions. Each pair fails the build ("constant overflows uintptr")
// on any target where the pinned lib types differ from what this file
// writes. On 64-bit targets the sizes are 168, 152 and 8 bytes.
const (
	ptrSize = unsafe.Sizeof(uintptr(0))
	// sqlite3_vfs: three int32 fields, padding to pointer alignment, then
	// pointers from pNext on.
	vfsPtrs = 12 + (ptrSize - 4)
	// sqlite3_io_methods: one int32 field padded to pointer size, then
	// pointers.
	ioPtrs = ptrSize
)

type (
	cvfs = lib.Tsqlite3_vfs
	cio  = lib.Tsqlite3_io_methods
)

var (
	_ [unsafe.Sizeof(cvfs{}) - (vfsPtrs + 19*ptrSize)]struct{}
	_ [(vfsPtrs + 19*ptrSize) - unsafe.Sizeof(cvfs{})]struct{}
	_ [unsafe.Sizeof(cio{}) - (ioPtrs + 18*ptrSize)]struct{}
	_ [(ioPtrs + 18*ptrSize) - unsafe.Sizeof(cio{})]struct{}
	_ [unsafe.Sizeof(lib.Tsqlite3_file{}) - ptrSize]struct{}
	_ [ptrSize - unsafe.Sizeof(lib.Tsqlite3_file{})]struct{}

	_ [unsafe.Offsetof(cvfs{}.FiVersion)]struct{}
	_ [-unsafe.Offsetof(cvfs{}.FiVersion)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FszOsFile) - 4]struct{}
	_ [4 - unsafe.Offsetof(cvfs{}.FszOsFile)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FmxPathname) - 8]struct{}
	_ [8 - unsafe.Offsetof(cvfs{}.FmxPathname)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FpNext) - vfsPtrs]struct{}
	_ [vfsPtrs - unsafe.Offsetof(cvfs{}.FpNext)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FzName) - (vfsPtrs + 1*ptrSize)]struct{}
	_ [(vfsPtrs + 1*ptrSize) - unsafe.Offsetof(cvfs{}.FzName)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FpAppData) - (vfsPtrs + 2*ptrSize)]struct{}
	_ [(vfsPtrs + 2*ptrSize) - unsafe.Offsetof(cvfs{}.FpAppData)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxOpen) - (vfsPtrs + 3*ptrSize)]struct{}
	_ [(vfsPtrs + 3*ptrSize) - unsafe.Offsetof(cvfs{}.FxOpen)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxDelete) - (vfsPtrs + 4*ptrSize)]struct{}
	_ [(vfsPtrs + 4*ptrSize) - unsafe.Offsetof(cvfs{}.FxDelete)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxAccess) - (vfsPtrs + 5*ptrSize)]struct{}
	_ [(vfsPtrs + 5*ptrSize) - unsafe.Offsetof(cvfs{}.FxAccess)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxFullPathname) - (vfsPtrs + 6*ptrSize)]struct{}
	_ [(vfsPtrs + 6*ptrSize) - unsafe.Offsetof(cvfs{}.FxFullPathname)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxDlOpen) - (vfsPtrs + 7*ptrSize)]struct{}
	_ [(vfsPtrs + 7*ptrSize) - unsafe.Offsetof(cvfs{}.FxDlOpen)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxDlError) - (vfsPtrs + 8*ptrSize)]struct{}
	_ [(vfsPtrs + 8*ptrSize) - unsafe.Offsetof(cvfs{}.FxDlError)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxDlSym) - (vfsPtrs + 9*ptrSize)]struct{}
	_ [(vfsPtrs + 9*ptrSize) - unsafe.Offsetof(cvfs{}.FxDlSym)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxDlClose) - (vfsPtrs + 10*ptrSize)]struct{}
	_ [(vfsPtrs + 10*ptrSize) - unsafe.Offsetof(cvfs{}.FxDlClose)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxRandomness) - (vfsPtrs + 11*ptrSize)]struct{}
	_ [(vfsPtrs + 11*ptrSize) - unsafe.Offsetof(cvfs{}.FxRandomness)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxSleep) - (vfsPtrs + 12*ptrSize)]struct{}
	_ [(vfsPtrs + 12*ptrSize) - unsafe.Offsetof(cvfs{}.FxSleep)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxCurrentTime) - (vfsPtrs + 13*ptrSize)]struct{}
	_ [(vfsPtrs + 13*ptrSize) - unsafe.Offsetof(cvfs{}.FxCurrentTime)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxGetLastError) - (vfsPtrs + 14*ptrSize)]struct{}
	_ [(vfsPtrs + 14*ptrSize) - unsafe.Offsetof(cvfs{}.FxGetLastError)]struct{}
	_ [unsafe.Offsetof(cvfs{}.FxCurrentTimeInt64) - (vfsPtrs + 15*ptrSize)]struct{}
	_ [(vfsPtrs + 15*ptrSize) - unsafe.Offsetof(cvfs{}.FxCurrentTimeInt64)]struct{}

	_ [unsafe.Offsetof(cio{}.FiVersion)]struct{}
	_ [-unsafe.Offsetof(cio{}.FiVersion)]struct{}
	_ [unsafe.Offsetof(cio{}.FxClose) - ioPtrs]struct{}
	_ [ioPtrs - unsafe.Offsetof(cio{}.FxClose)]struct{}
	_ [unsafe.Offsetof(cio{}.FxRead) - (ioPtrs + 1*ptrSize)]struct{}
	_ [(ioPtrs + 1*ptrSize) - unsafe.Offsetof(cio{}.FxRead)]struct{}
	_ [unsafe.Offsetof(cio{}.FxWrite) - (ioPtrs + 2*ptrSize)]struct{}
	_ [(ioPtrs + 2*ptrSize) - unsafe.Offsetof(cio{}.FxWrite)]struct{}
	_ [unsafe.Offsetof(cio{}.FxTruncate) - (ioPtrs + 3*ptrSize)]struct{}
	_ [(ioPtrs + 3*ptrSize) - unsafe.Offsetof(cio{}.FxTruncate)]struct{}
	_ [unsafe.Offsetof(cio{}.FxSync) - (ioPtrs + 4*ptrSize)]struct{}
	_ [(ioPtrs + 4*ptrSize) - unsafe.Offsetof(cio{}.FxSync)]struct{}
	_ [unsafe.Offsetof(cio{}.FxFileSize) - (ioPtrs + 5*ptrSize)]struct{}
	_ [(ioPtrs + 5*ptrSize) - unsafe.Offsetof(cio{}.FxFileSize)]struct{}
	_ [unsafe.Offsetof(cio{}.FxLock) - (ioPtrs + 6*ptrSize)]struct{}
	_ [(ioPtrs + 6*ptrSize) - unsafe.Offsetof(cio{}.FxLock)]struct{}
	_ [unsafe.Offsetof(cio{}.FxUnlock) - (ioPtrs + 7*ptrSize)]struct{}
	_ [(ioPtrs + 7*ptrSize) - unsafe.Offsetof(cio{}.FxUnlock)]struct{}
	_ [unsafe.Offsetof(cio{}.FxCheckReservedLock) - (ioPtrs + 8*ptrSize)]struct{}
	_ [(ioPtrs + 8*ptrSize) - unsafe.Offsetof(cio{}.FxCheckReservedLock)]struct{}
	_ [unsafe.Offsetof(cio{}.FxFileControl) - (ioPtrs + 9*ptrSize)]struct{}
	_ [(ioPtrs + 9*ptrSize) - unsafe.Offsetof(cio{}.FxFileControl)]struct{}
	_ [unsafe.Offsetof(cio{}.FxSectorSize) - (ioPtrs + 10*ptrSize)]struct{}
	_ [(ioPtrs + 10*ptrSize) - unsafe.Offsetof(cio{}.FxSectorSize)]struct{}
	_ [unsafe.Offsetof(cio{}.FxDeviceCharacteristics) - (ioPtrs + 11*ptrSize)]struct{}
	_ [(ioPtrs + 11*ptrSize) - unsafe.Offsetof(cio{}.FxDeviceCharacteristics)]struct{}
	_ [unsafe.Offsetof(cio{}.FxShmMap) - (ioPtrs + 12*ptrSize)]struct{}
	_ [(ioPtrs + 12*ptrSize) - unsafe.Offsetof(cio{}.FxShmMap)]struct{}
	_ [unsafe.Offsetof(cio{}.FxShmLock) - (ioPtrs + 13*ptrSize)]struct{}
	_ [(ioPtrs + 13*ptrSize) - unsafe.Offsetof(cio{}.FxShmLock)]struct{}
	_ [unsafe.Offsetof(cio{}.FxShmBarrier) - (ioPtrs + 14*ptrSize)]struct{}
	_ [(ioPtrs + 14*ptrSize) - unsafe.Offsetof(cio{}.FxShmBarrier)]struct{}
	_ [unsafe.Offsetof(cio{}.FxShmUnmap) - (ioPtrs + 15*ptrSize)]struct{}
	_ [(ioPtrs + 15*ptrSize) - unsafe.Offsetof(cio{}.FxShmUnmap)]struct{}

	_ [unsafe.Offsetof(lib.Tsqlite3_file{}.FpMethods)]struct{}
	_ [-unsafe.Offsetof(lib.Tsqlite3_file{}.FpMethods)]struct{}
	_ [unsafe.Offsetof(cfile{}.pMethods)]struct{}
	_ [-unsafe.Offsetof(cfile{}.pMethods)]struct{}
	_ [unsafe.Offsetof(cfile{}.handle) - ptrSize]struct{}
	_ [ptrSize - unsafe.Offsetof(cfile{}.handle)]struct{}
)

// mxPathname is the native default VFS's limit on a full name, in bytes:
// MAX_PATHNAME (512) in the unix VFS and MAX_PATH*4 (1040) in win32.
func mxPathname() int32 {
	if runtime.GOOS == "windows" {
		return 1040
	}
	return 512
}

var errNoMem = errors.New("rootvfs: out of memory")

// The one sqlite3_io_methods (version 2: shared memory, no xFetch) that every
// open file uses. It lives in libc memory, is allocated on first use and is
// never freed.
var (
	ioMethodsMu  sync.Mutex
	ioMethodsPtr atomic.Uintptr
)

// ioMethods returns the shared sqlite3_io_methods, or 0 if it cannot be
// allocated. A failed allocation is not remembered: the next registration
// tries again.
func ioMethods() uintptr {
	if p := ioMethodsPtr.Load(); p != 0 {
		return p
	}
	ioMethodsMu.Lock()
	defer ioMethodsMu.Unlock()
	if p := ioMethodsPtr.Load(); p != 0 {
		return p
	}
	p := newIOMethods()
	ioMethodsPtr.Store(p)
	return p
}

// newIOMethods allocates and fills a sqlite3_io_methods, or returns 0.
func newIOMethods() uintptr {
	tls := libc.NewTLS()
	defer tls.Close()
	p := libc.Xmalloc(tls, libc.Tsize_t(unsafe.Sizeof(cio{})))
	if p == 0 {
		return 0
	}
	*(*cio)(cptr(p)) = cio{
		FiVersion:               2,
		FxClose:                 fp((func(*libc.TLS, uintptr) int32)(ioClose)),
		FxRead:                  fp((func(*libc.TLS, uintptr, uintptr, int32, int64) int32)(ioRead)),
		FxWrite:                 fp((func(*libc.TLS, uintptr, uintptr, int32, int64) int32)(ioWrite)),
		FxTruncate:              fp((func(*libc.TLS, uintptr, int64) int32)(ioTruncate)),
		FxSync:                  fp((func(*libc.TLS, uintptr, int32) int32)(ioSync)),
		FxFileSize:              fp((func(*libc.TLS, uintptr, uintptr) int32)(ioFileSize)),
		FxLock:                  fp((func(*libc.TLS, uintptr, int32) int32)(ioLock)),
		FxUnlock:                fp((func(*libc.TLS, uintptr, int32) int32)(ioUnlock)),
		FxCheckReservedLock:     fp((func(*libc.TLS, uintptr, uintptr) int32)(ioCheckReservedLock)),
		FxFileControl:           fp((func(*libc.TLS, uintptr, int32, uintptr) int32)(ioFileControl)),
		FxSectorSize:            fp((func(*libc.TLS, uintptr) int32)(ioSectorSize)),
		FxDeviceCharacteristics: fp((func(*libc.TLS, uintptr) int32)(ioDeviceCharacteristics)),
		FxShmMap:                fp((func(*libc.TLS, uintptr, int32, int32, int32, uintptr) int32)(ioShmMap)),
		FxShmLock:               fp((func(*libc.TLS, uintptr, int32, int32, int32) int32)(ioShmLock)),
		FxShmBarrier:            fp((func(*libc.TLS, uintptr))(ioShmBarrier)),
		FxShmUnmap:              fp((func(*libc.TLS, uintptr, int32) int32)(ioShmUnmap)),
	}
	return p
}

// register allocates g's sqlite3_vfs and name in libc memory and registers
// the VFS with SQLite, not as the default. pAppData holds g's handle.
func register(g *Gen) error {
	if ioMethods() == 0 {
		return errNoMem
	}
	tls := libc.NewTLS()
	defer tls.Close()
	zName, err := libc.CString(g.name)
	if err != nil {
		return errNoMem
	}
	p := libc.Xmalloc(tls, libc.Tsize_t(unsafe.Sizeof(cvfs{})))
	if p == 0 {
		libc.Xfree(tls, zName)
		return errNoMem
	}
	*(*cvfs)(cptr(p)) = cvfs{
		FiVersion:          2,
		FszOsFile:          int32(unsafe.Sizeof(cfile{})),
		FmxPathname:        mxPathname(),
		FzName:             zName,
		FpAppData:          g.handle,
		FxOpen:             fp((func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32)(vfsOpen)),
		FxDelete:           fp((func(*libc.TLS, uintptr, uintptr, int32) int32)(vfsDelete)),
		FxAccess:           fp((func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32)(vfsAccess)),
		FxFullPathname:     fp((func(*libc.TLS, uintptr, uintptr, int32, uintptr) int32)(vfsFullPathname)),
		FxDlOpen:           fp((func(*libc.TLS, uintptr, uintptr) uintptr)(vfsDlOpen)),
		FxDlError:          fp((func(*libc.TLS, uintptr, int32, uintptr))(vfsDlError)),
		FxDlSym:            fp((func(*libc.TLS, uintptr, uintptr, uintptr) uintptr)(vfsDlSym)),
		FxDlClose:          fp((func(*libc.TLS, uintptr, uintptr))(vfsDlClose)),
		FxRandomness:       fp((func(*libc.TLS, uintptr, int32, uintptr) int32)(vfsRandomness)),
		FxSleep:            fp((func(*libc.TLS, uintptr, int32) int32)(vfsSleep)),
		FxCurrentTime:      fp((func(*libc.TLS, uintptr, uintptr) int32)(vfsCurrentTime)),
		FxGetLastError:     fp((func(*libc.TLS, uintptr, int32, uintptr) int32)(vfsGetLastError)),
		FxCurrentTimeInt64: fp((func(*libc.TLS, uintptr, uintptr) int32)(vfsCurrentTimeInt64)),
	}
	if rc := lib.Xsqlite3_vfs_register(tls, p, 0); rc != lib.SQLITE_OK {
		libc.Xfree(tls, p)
		libc.Xfree(tls, zName)
		return fmt.Errorf("rootvfs: cannot register the VFS: SQLite error %d", rc)
	}
	g.vfs, g.zName = p, zName
	return nil
}

// unregister removes g's VFS from SQLite and frees its memory. SQLite no
// longer finds the name, and nothing may call the VFS afterwards.
func unregister(g *Gen) {
	if g.vfs == 0 {
		return
	}
	tls := libc.NewTLS()
	defer tls.Close()
	lib.Xsqlite3_vfs_unregister(tls, g.vfs)
	libc.Xfree(tls, g.vfs)
	libc.Xfree(tls, g.zName)
	g.vfs, g.zName = 0, 0
}

// findVFS returns the address of the registered VFS called name, or 0.
func findVFS(name string) uintptr {
	tls := libc.NewTLS()
	defer tls.Close()
	z, err := libc.CString(name)
	if err != nil {
		return 0
	}
	defer libc.Xfree(tls, z)
	return lib.Xsqlite3_vfs_find(tls, z)
}

// genOf returns the generation behind the sqlite3_vfs at pVfs, or nil.
func genOf(pVfs uintptr) *Gen {
	return genByHandle((*cvfs)(cptr(pVfs)).FpAppData)
}

// fileOf returns the open file behind the sqlite3_file at pFile, or nil.
func fileOf(pFile uintptr) *file {
	return fileByHandle((*cfile)(cptr(pFile)).handle)
}

// recoverRC turns a panic in a callback into SQLITE_IOERR.
func recoverRC(rc *int32) {
	if recover() != nil {
		*rc = lib.SQLITE_IOERR
	}
}

// recoverVoid contains a panic in a callback that returns no status.
func recoverVoid() { recover() }

// The callbacks. Each converts SQLite's C arguments, calls the Go method that
// serves it and converts the result back. Failures are SQLite result codes;
// a panic becomes SQLITE_IOERR.

func vfsOpen(tls *libc.TLS, pVfs, zName, pFile uintptr, flags int32, pOutFlags uintptr) (rc int32) {
	defer recoverRC(&rc)
	cf := (*cfile)(cptr(pFile))
	cf.pMethods, cf.handle = 0, 0
	g := genOf(pVfs)
	if g == nil {
		return lib.SQLITE_CANTOPEN
	}
	var name string
	if zName != 0 {
		name = libc.GoString(zName)
	}
	f, outFlags, rc := g.xOpen(name, zName == 0, flags)
	if rc != lib.SQLITE_OK {
		return rc
	}
	cf.handle = addFile(f)
	cf.pMethods = ioMethods()
	if pOutFlags != 0 {
		*(*int32)(cptr(pOutFlags)) = outFlags
	}
	return lib.SQLITE_OK
}

func vfsDelete(tls *libc.TLS, pVfs, zName uintptr, syncDir int32) (rc int32) {
	defer recoverRC(&rc)
	g := genOf(pVfs)
	if g == nil {
		return lib.SQLITE_IOERR_DELETE
	}
	return g.xDelete(libc.GoString(zName), syncDir != 0)
}

func vfsAccess(tls *libc.TLS, pVfs, zName uintptr, flags int32, pResOut uintptr) (rc int32) {
	defer recoverRC(&rc)
	*(*int32)(cptr(pResOut)) = 0
	g := genOf(pVfs)
	if g == nil {
		return lib.SQLITE_IOERR_ACCESS
	}
	ok, rc := g.xAccess(libc.GoString(zName), flags)
	if ok {
		*(*int32)(cptr(pResOut)) = 1
	}
	return rc
}

// vfsFullPathname writes the full name into zOut, a buffer of nOut bytes. A
// name that does not fit, with its terminating NUL, is SQLITE_CANTOPEN, as
// natively.
func vfsFullPathname(tls *libc.TLS, pVfs, zName uintptr, nOut int32, zOut uintptr) (rc int32) {
	defer recoverRC(&rc)
	g := genOf(pVfs)
	if g == nil {
		return lib.SQLITE_CANTOPEN
	}
	out, rc := g.xFullPathname(libc.GoString(zName))
	if rc != lib.SQLITE_OK && rc != lib.SQLITE_OK_SYMLINK {
		return rc
	}
	if len(out)+1 > int(nOut) {
		return lib.SQLITE_CANTOPEN
	}
	b := unsafe.Slice((*byte)(cptr(zOut)), len(out)+1)
	copy(b, out)
	b[len(out)] = 0
	return rc
}

// vfsDlOpen and the other extension methods always fail: qh loads no
// extensions.
func vfsDlOpen(tls *libc.TLS, pVfs, zFilename uintptr) (h uintptr) {
	defer recoverVoid()
	return 0
}

func vfsDlError(tls *libc.TLS, pVfs uintptr, nByte int32, zErrMsg uintptr) {
	defer recoverVoid()
	if nByte > 0 {
		*(*byte)(cptr(zErrMsg)) = 0
	}
}

func vfsDlSym(tls *libc.TLS, pVfs, pHandle, zSymbol uintptr) (sym uintptr) {
	defer recoverVoid()
	return 0
}

func vfsDlClose(tls *libc.TLS, pVfs, pHandle uintptr) {
	defer recoverVoid()
}

// vfsRandomness fills zOut with nByte random bytes and returns nByte.
func vfsRandomness(tls *libc.TLS, pVfs uintptr, nByte int32, zOut uintptr) (n int32) {
	defer recoverVoid()
	if nByte <= 0 {
		return 0
	}
	if _, err := rand.Read(unsafe.Slice((*byte)(cptr(zOut)), nByte)); err != nil {
		return 0
	}
	return nByte
}

// vfsSleep sleeps for micros microseconds and returns how long it slept.
func vfsSleep(tls *libc.TLS, pVfs uintptr, micros int32) (slept int32) {
	defer recoverVoid()
	if micros > 0 {
		time.Sleep(time.Duration(micros) * time.Microsecond)
	}
	return micros
}

// unixEpoch is 1970-01-01 as a Julian day number in milliseconds.
const unixEpoch = 24405875 * 8640000

// nowJulianMillis returns the time as a Julian day number in milliseconds,
// as unixCurrentTimeInt64 does.
func nowJulianMillis() int64 {
	return unixEpoch + time.Now().UnixMilli()
}

func vfsCurrentTime(tls *libc.TLS, pVfs, pTime uintptr) (rc int32) {
	defer recoverRC(&rc)
	*(*float64)(cptr(pTime)) = float64(nowJulianMillis()) / 86400000.0
	return lib.SQLITE_OK
}

func vfsGetLastError(tls *libc.TLS, pVfs uintptr, nBuf int32, zBuf uintptr) (rc int32) {
	defer recoverVoid()
	return 0
}

func vfsCurrentTimeInt64(tls *libc.TLS, pVfs, pTime uintptr) (rc int32) {
	defer recoverRC(&rc)
	*(*int64)(cptr(pTime)) = nowJulianMillis()
	return lib.SQLITE_OK
}

// ioClose closes the file. Dropping its handle comes last: once the
// generation's open-file count reaches zero, teardown may unregister the VFS
// and close the root at once. The deferred drop also runs if xClose panics,
// before recoverRC contains the panic, so teardown is never left waiting.
func ioClose(tls *libc.TLS, pFile uintptr) (rc int32) {
	defer recoverRC(&rc)
	h := (*cfile)(cptr(pFile)).handle
	f := fileByHandle(h)
	if f == nil {
		return lib.SQLITE_IOERR_CLOSE
	}
	defer dropFile(h)
	return f.xClose()
}

// cbytes returns the n bytes of C memory at p as a slice.
func cbytes(p uintptr, n int32) []byte {
	return unsafe.Slice((*byte)(cptr(p)), n)
}

func ioRead(tls *libc.TLS, pFile, pBuf uintptr, iAmt int32, iOfst int64) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil || iAmt < 0 {
		return lib.SQLITE_IOERR_READ
	}
	return f.xRead(cbytes(pBuf, iAmt), iOfst)
}

func ioWrite(tls *libc.TLS, pFile, pBuf uintptr, iAmt int32, iOfst int64) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil || iAmt < 0 {
		return lib.SQLITE_IOERR_WRITE
	}
	return f.xWrite(cbytes(pBuf, iAmt), iOfst)
}

func ioTruncate(tls *libc.TLS, pFile uintptr, size int64) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_TRUNCATE
	}
	return f.xTruncate(size)
}

func ioSync(tls *libc.TLS, pFile uintptr, flags int32) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_FSYNC
	}
	return f.xSync(flags)
}

func ioFileSize(tls *libc.TLS, pFile, pSize uintptr) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_FSTAT
	}
	n, rc := f.xFileSize()
	*(*int64)(cptr(pSize)) = n
	return rc
}

func ioLock(tls *libc.TLS, pFile uintptr, level int32) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_LOCK
	}
	return f.xLock(level)
}

func ioUnlock(tls *libc.TLS, pFile uintptr, level int32) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_UNLOCK
	}
	return f.xUnlock(level)
}

func ioCheckReservedLock(tls *libc.TLS, pFile, pResOut uintptr) (rc int32) {
	defer recoverRC(&rc)
	*(*int32)(cptr(pResOut)) = 0
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_CHECKRESERVEDLOCK
	}
	held, rc := f.xCheckReservedLock()
	if held {
		*(*int32)(cptr(pResOut)) = 1
	}
	return rc
}

// ioFileControl serves the file controls the pager uses and returns
// SQLITE_NOTFOUND for the rest.
func ioFileControl(tls *libc.TLS, pFile uintptr, op int32, pArg uintptr) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_NOTFOUND
	}
	switch op {
	case lib.SQLITE_FCNTL_LOCKSTATE:
		*(*int32)(cptr(pArg)) = f.lockState()
	case lib.SQLITE_FCNTL_SIZE_HINT:
		return f.sizeHint(*(*int64)(cptr(pArg)))
	case lib.SQLITE_FCNTL_CHUNK_SIZE:
		f.setChunkSize(*(*int32)(cptr(pArg)))
	case lib.SQLITE_FCNTL_HAS_MOVED:
		*(*int32)(cptr(pArg)) = 0
		if f.hasMoved() {
			*(*int32)(cptr(pArg)) = 1
		}
	case lib.SQLITE_FCNTL_VFSNAME:
		// SQLite frees the name with sqlite3_free.
		name := f.g.name
		p := lib.Xsqlite3_malloc(tls, int32(len(name)+1))
		if p == 0 {
			return lib.SQLITE_NOMEM
		}
		b := cbytes(p, int32(len(name)+1))
		copy(b, name)
		b[len(name)] = 0
		*(*uintptr)(cptr(pArg)) = p
	case lib.SQLITE_FCNTL_POWERSAFE_OVERWRITE:
		arg := (*int32)(cptr(pArg))
		*arg = f.modeBit(ctrlPSOW, *arg)
	case lib.SQLITE_FCNTL_PERSIST_WAL:
		arg := (*int32)(cptr(pArg))
		*arg = f.modeBit(ctrlPersistWAL, *arg)
	default:
		return lib.SQLITE_NOTFOUND
	}
	return lib.SQLITE_OK
}

func ioSectorSize(tls *libc.TLS, pFile uintptr) (n int32) {
	defer recoverVoid()
	if f := fileOf(pFile); f != nil {
		return f.xSectorSize()
	}
	return lib.SQLITE_DEFAULT_SECTOR_SIZE
}

func ioDeviceCharacteristics(tls *libc.TLS, pFile uintptr) (flags int32) {
	defer recoverVoid()
	if f := fileOf(pFile); f != nil {
		return f.xDeviceCharacteristics()
	}
	return 0
}

// The shared-memory methods serve WAL mode's wal-index (the -shm file).

func ioShmMap(tls *libc.TLS, pFile uintptr, iPg, pgsz, bExtend int32, pp uintptr) (rc int32) {
	defer recoverRC(&rc)
	*(*uintptr)(cptr(pp)) = 0
	f := fileOf(pFile)
	if f == nil || iPg < 0 || pgsz <= 0 {
		return lib.SQLITE_IOERR_SHMMAP
	}
	p, rc := f.xShmMap(iPg, pgsz, bExtend != 0)
	*(*uintptr)(cptr(pp)) = p
	return rc
}

func ioShmLock(tls *libc.TLS, pFile uintptr, offset, n, flags int32) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_IOERR_SHMLOCK
	}
	return f.xShmLock(offset, n, flags)
}

func ioShmBarrier(tls *libc.TLS, pFile uintptr) {
	defer recoverVoid()
	if f := fileOf(pFile); f != nil {
		f.xShmBarrier()
	}
}

func ioShmUnmap(tls *libc.TLS, pFile uintptr, deleteFlag int32) (rc int32) {
	defer recoverRC(&rc)
	f := fileOf(pFile)
	if f == nil {
		return lib.SQLITE_OK
	}
	return f.xShmUnmap(deleteFlag != 0)
}

// mmapAddr returns the address of b, memory that mmap returned. That memory
// is outside the Go heap, so the collector never moves or frees it, and
// SQLite may hold its address until munmap.
func mmapAddr(b []byte) uintptr {
	return uintptr(unsafe.Pointer(unsafe.SliceData(b)))
}
