//go:build linux || darwin || windows

package rootvfs

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"modernc.org/libc"
	msqlite "modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
	"github.com/anderson-0/qh/internal/sqliteuri"
)

func TestMain(m *testing.M) {
	rootvfstest.HelperMain()
	if os.Getenv("QH_ROOTVFS_TEST_LOCKS") == "posix" {
		SetLockSchemeForTest(true)
	}
	os.Exit(m.Run())
}

// The DSN queries qh's engine uses.
const (
	queryRW = "mode=rw&_busy_timeout=5000"
	queryRO = "mode=ro&_busy_timeout=5000&_query_only=1"
)

// env is one test's directories: a --sqlite-root stand-in holding the
// workspace directory under test and a sibling workspace, and a directory
// outside both. The sibling and the outside directory hold sentinels. A
// tripwire watches all three, and at the end of the test the sentinels, the
// tripwire and the descriptors this package holds are checked.
type env struct {
	base string // holds everything below
	root string // the workspace directory under test
	sib  string // a sibling workspace
	out  string // a directory outside --sqlite-root
	db   string // root/x.db
	tw   *rootvfstest.Tripwire
}

// newEnv creates the directories under t.TempDir(). setup, run before the
// tripwire is installed, may create files in them with the default VFS.
func newEnv(t *testing.T, setup func(t *testing.T, e *env)) *env {
	t.Helper()
	return newEnvIn(t, t.TempDir(), setup)
}

// needPlatform skips t where Open refuses this platform: Windows, until its
// half of the VFS is written.
func needPlatform(t testing.TB) {
	t.Helper()
	if platformErr != nil {
		t.Skip("rootvfs: " + platformErr.Error() + " until the Windows half is written")
	}
}

// newEnvIn is newEnv under base, for tests that need short paths (Unix
// socket names are limited to about 100 bytes).
func newEnvIn(t *testing.T, base string, setup func(t *testing.T, e *env)) *env {
	t.Helper()
	needPlatform(t)
	e := &env{
		base: base,
		root: filepath.Join(base, "sqlite", "ws"),
		sib:  filepath.Join(base, "sqlite", "wsb"),
		out:  filepath.Join(base, "outside"),
	}
	e.db = filepath.Join(e.root, "x.db")
	for _, d := range []string{e.root, e.sib, e.out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if setup != nil {
		setup(t, e)
	}
	sn := rootvfstest.PlantSentinels(t, e.sib, e.out)
	e.tw = rootvfstest.InstallTripwire(t, e.root, e.sib, e.out)
	t.Cleanup(func() {
		e.tw.Check(t)
		sn.Check(t)
		rootvfstest.Audit(t, OpenDescriptors, e.root, os.TempDir())
	})
	return e
}

// nativeExec opens path with the default VFS, creating it, runs stmts and
// closes it. Call it before the tripwire is installed, or on files outside
// the watched directories.
func nativeExec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteuri.File(path, "mode=rwc"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// fixture creates root/x.db with a table t holding rows rows, in rollback
// mode.
func fixture(rows int) func(t *testing.T, e *env) {
	return func(t *testing.T, e *env) {
		nativeExec(t, e.db, "PRAGMA journal_mode=DELETE", "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)",
			"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < "+strconv.Itoa(rows)+") INSERT INTO t (v) SELECT 'row ' || i FROM c")
	}
}

// mkfifo creates a FIFO; platforms without FIFOs fail.
var mkfifo = func(string) error { return errors.New("no FIFOs on this platform") }

// openDB opens a generation for path under the env's workspace directory
// and a database/sql pool over it, both closed at the end of the test.
func (e *env) openDB(t *testing.T, path string, readOnly bool, pool int) (*Gen, *sql.DB) {
	t.Helper()
	g, err := Open(Config{Root: e.root, Path: path, ReadOnly: readOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	q := queryRW
	if readOnly {
		q = queryRO
	}
	cn, err := g.Connector(g.DSN(q))
	if err != nil {
		g.Close()
		t.Fatal(err)
	}
	db := sql.OpenDB(cn)
	db.SetMaxOpenConns(pool)
	db.SetMaxIdleConns(pool)
	t.Cleanup(func() {
		db.Close()
		g.Close()
		waitClosed(t, g.Closed())
	})
	return g, db
}

// sqliteCode returns the primary result code of an SQLite error, or -1.
func sqliteCode(err error) int {
	var se *msqlite.Error
	if errors.As(err, &se) {
		return se.Code() & 0xff
	}
	return -1
}

// opens records xOpen calls: root-relative names ("" for temporary files)
// and flags.
type opens struct {
	mu    sync.Mutex
	calls []openCall
}

type openCall struct {
	rel   string
	flags int32
}

// traceOpens records every xOpen until the test ends.
func traceOpens(t *testing.T) *opens {
	o := &opens{}
	f := func(rel string, flags int32) {
		o.mu.Lock()
		o.calls = append(o.calls, openCall{rel, flags})
		o.mu.Unlock()
	}
	openTrace.Store(&f)
	t.Cleanup(func() { openTrace.Store(nil) })
	return o
}

func (o *opens) list() []openCall {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.calls)
}

// hookOps records every test-hook operation until the test ends.
type hookOps struct {
	mu  sync.Mutex
	ops []string
}

func traceHook(t *testing.T) *hookOps {
	h := &hookOps{}
	SetTestHook(func(op Op, name string) {
		h.mu.Lock()
		h.ops = append(h.ops, string(op)+" "+name)
		h.mu.Unlock()
	})
	t.Cleanup(func() { SetTestHook(nil) })
	return h
}

func (h *hookOps) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ops)
}

func (h *hookOps) reset() {
	h.mu.Lock()
	h.ops = nil
	h.mu.Unlock()
}

// Direct calls of the VFS callbacks, with names in libc memory as SQLite
// passes them.

func cname(tls *libc.TLS, s string) uintptr {
	// Names are double-NUL terminated, as SQLite passes them.
	p := libc.Xmalloc(tls, libc.Tsize_t(len(s)+2))
	if p == 0 {
		panic("out of memory")
	}
	b := unsafe.Slice((*byte)(cptr(p)), len(s)+2)
	copy(b, s)
	b[len(s)], b[len(s)+1] = 0, 0
	return p
}

func callAccess(g *Gen, name string, flags int32) (res, rc int32) {
	tls := libc.NewTLS()
	defer tls.Close()
	z := cname(tls, name)
	defer libc.Xfree(tls, z)
	out := tls.Alloc(4)
	defer tls.Free(4)
	rc = vfsAccess(tls, g.vfs, z, flags, out)
	return *(*int32)(cptr(out)), rc
}

func callDelete(g *Gen, name string, syncDir bool) int32 {
	tls := libc.NewTLS()
	defer tls.Close()
	z := cname(tls, name)
	defer libc.Xfree(tls, z)
	var s int32
	if syncDir {
		s = 1
	}
	return vfsDelete(tls, g.vfs, z, s)
}

func callFullPathname(g *Gen, name string, nOut int32) (string, int32) {
	tls := libc.NewTLS()
	defer tls.Close()
	z := cname(tls, name)
	defer libc.Xfree(tls, z)
	out := tls.Alloc(int(nOut))
	defer tls.Free(int(nOut))
	*(*byte)(cptr(out)) = 0
	rc := vfsFullPathname(tls, g.vfs, z, nOut, out)
	if rc != lib.SQLITE_OK && rc != lib.SQLITE_OK_SYMLINK {
		return "", rc
	}
	return libc.GoString(out), rc
}

// callOpen opens name with flags through the VFS and closes it again. It
// returns xOpen's result code and output flags.
func callOpen(g *Gen, name string, flags int32) (rc, outFlags int32) {
	tls := libc.NewTLS()
	defer tls.Close()
	var z uintptr
	if name != "" {
		z = cname(tls, name)
		defer libc.Xfree(tls, z)
	}
	pf := libc.Xcalloc(tls, 1, libc.Tsize_t(unsafe.Sizeof(cfile{})))
	defer libc.Xfree(tls, pf)
	po := tls.Alloc(4)
	defer tls.Free(4)
	rc = vfsOpen(tls, g.vfs, z, pf, flags, po)
	if rc == lib.SQLITE_OK {
		outFlags = *(*int32)(cptr(po))
		if (*cfile)(cptr(pf)).pMethods == 0 {
			panic("xOpen succeeded without methods")
		}
		ioClose(tls, pf)
	} else if (*cfile)(cptr(pf)).pMethods != 0 {
		panic("xOpen failed but left methods set")
	}
	return rc, outFlags
}

// withTimeout runs f and fails the test if it does not return within d.
func withTimeout(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

func TestVFSSelection(t *testing.T) {
	e := newEnv(t, fixture(3))
	o := traceOpens(t)

	for _, ro := range []bool{false, true} {
		_, db := e.openDB(t, e.db, ro, 1)
		var n int
		if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 3 {
			t.Fatalf("count = %d, %v; want 3", n, err)
		}
		db.Close()
	}
	var mains []int32
	for _, c := range o.list() {
		if c.rel == "x.db" && c.flags&typeMask == lib.SQLITE_OPEN_MAIN_DB {
			mains = append(mains, c.flags)
		}
	}
	if want := []int32{0x142, 0x141}; !slices.Equal(mains, want) {
		t.Errorf("main-file open flags = %#x, want %#x", mains, want)
	}

	// A plain connection elsewhere uses the default VFS only.
	other := filepath.Join(t.TempDir(), "plain")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	before := len(o.list())
	otw := rootvfstest.InstallTripwire(t, other)
	nativeExec(t, filepath.Join(other, "p.db"), "CREATE TABLE p (a)", "INSERT INTO p VALUES (1)")
	if len(otw.Calls()) == 0 {
		t.Error("the plain connection made no default-VFS calls")
	}
	if after := len(o.list()); after != before {
		t.Errorf("the plain connection reached this VFS %d times", after-before)
	}
}

func TestVFSRollbackWrite(t *testing.T) {
	e := newEnv(t, fixture(3))
	g, db := e.openDB(t, e.db, false, 2)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	o := traceOpens(t)
	h := traceHook(t)

	if _, err := db.Exec("INSERT INTO t (v) VALUES ('new')"); err != nil {
		t.Fatal(err)
	}
	var journal []int32
	for _, c := range o.list() {
		if c.rel == "x.db-journal" {
			journal = append(journal, c.flags)
		}
	}
	if !slices.Equal(journal, []int32{0x806}) {
		t.Errorf("journal opens = %#x, want [0x806]", journal)
	}
	ops := h.list()
	for _, want := range []string{"openfile x.db-journal", "dirsync .", "unlink x.db-journal"} {
		if !slices.Contains(ops, want) {
			t.Errorf("no %q among the hooks %q", want, ops)
		}
	}
	if slices.ContainsFunc(ops, func(op string) bool { return strings.HasPrefix(op, "openparent") }) {
		t.Errorf("the write opened a directory again instead of using the held parent: %q", ops)
	}
	if _, err := os.Lstat(e.db + "-journal"); !os.IsNotExist(err) {
		t.Errorf("journal left behind: %v", err)
	}
	var ic string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ic); err != nil || ic != "ok" {
		t.Fatalf("integrity_check = %q, %v", ic, err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 4 {
		t.Fatalf("count = %d, %v; want 4", n, err)
	}
	if p := g.parent.Load(); p == nil || p.dir != "." {
		t.Errorf("held parent = %+v, want the workspace directory", p)
	}
}

// TestVFSNativeAnswers compares xAccess, xDelete and xFullPathname with the
// default VFS's own methods on the same names inside the root.
func TestVFSNativeAnswers(t *testing.T) {
	e := newEnv(t, func(t *testing.T, e *env) {
		nativeExec(t, e.db, "CREATE TABLE t (a)")
		for _, d := range []string{"sub", filepath.Join("sub", "inner")} {
			if err := os.Mkdir(filepath.Join(e.root, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	})
	g, db := e.openDB(t, e.db, false, 1)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}

	// Entries in the held parent's directory and in a subdirectory, which
	// the root walk serves.
	for _, dir := range []string{e.root, filepath.Join(e.root, "sub")} {
		mk := func(name string, data string) string {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		}
		reg := mk("a.db", "data")
		zero := mk("z.db-wal", "")
		sub := filepath.Join(dir, "d")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "l.db")
		if err := os.Symlink("a.db", link); err != nil {
			t.Fatal(err)
		}
		zlink := filepath.Join(dir, "lz.db")
		if err := os.Symlink("z.db-wal", zlink); err != nil {
			t.Fatal(err)
		}
		names := []string{reg, zero, sub, link, zlink, filepath.Join(dir, "missing.db")}
		if runtime.GOOS != "windows" {
			fifo := filepath.Join(dir, "f")
			if err := mkfifo(fifo); err != nil {
				t.Fatal(err)
			}
			names = append(names, fifo)
		}
		for _, name := range names {
			logical := filepath.Join(g.m.prefix, strings.TrimPrefix(name, e.root))
			for _, flags := range []int32{lib.SQLITE_ACCESS_EXISTS} {
				got, rc := callAccess(g, logical, flags)
				want, wrc := rootvfstest.NativeAccess(logical, flags)
				if got != want || rc != wrc {
					t.Errorf("xAccess(%s, %d) = %d, rc %d; native %d, rc %d", name, flags, got, rc, want, wrc)
				}
			}
			if got, rc := callAccess(g, logical, lib.SQLITE_ACCESS_READWRITE); got != 0 || rc != lib.SQLITE_OK {
				t.Errorf("xAccess(%s, READWRITE) = %d, rc %d; want 0, 0", name, got, rc)
			}
		}
	}

	// xDelete: a missing file, a directory (not removed) and a file, here
	// and in a native copy of the tree.
	nat := t.TempDir()
	for _, dir := range []string{e.root, nat} {
		if err := os.WriteFile(filepath.Join(dir, "del.db"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "deldir"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		want int32
	}{
		{"nothere.db", lib.SQLITE_IOERR_DELETE_NOENT},
		{"deldir", lib.SQLITE_IOERR_DELETE},
		{"del.db", lib.SQLITE_OK},
		{"sub/nothere.db", lib.SQLITE_IOERR_DELETE_NOENT},
	} {
		got := callDelete(g, filepath.Join(g.m.prefix, c.name), false)
		native := rootvfstest.NativeDelete(filepath.Join(nat, c.name), false)
		if c.name == "sub/nothere.db" {
			native = c.want // the native tree has no sub
		}
		if got != c.want || native != c.want {
			t.Errorf("xDelete(%s) = %d, native %d; want %d", c.name, got, native, c.want)
		}
	}
	if fi, err := os.Stat(filepath.Join(e.root, "deldir")); err != nil || !fi.IsDir() {
		t.Errorf("xDelete removed a directory: %v", err)
	}
	if got := callDelete(g, filepath.Join(g.m.prefix, "a.db"), true); got != lib.SQLITE_OK {
		t.Errorf("xDelete with a directory sync = %d", got)
	}
}

func TestVFSNativeFullPathname(t *testing.T) {
	e := newEnv(t, func(t *testing.T, e *env) {
		r := e.root
		for _, d := range []string{"sub", "sub/inner"} {
			if err := os.Mkdir(filepath.Join(r, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{"x.db", "sub/y.db"} {
			if err := os.WriteFile(filepath.Join(r, f), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for link, target := range map[string]string{
			"rel.db":    "x.db",
			"lnkdir":    "sub",
			"deep":      "sub/inner",
			"chain.db":  "rel.db",
			"sub/up.db": "../x.db",
		} {
			if err := os.Symlink(target, filepath.Join(r, link)); err != nil {
				t.Fatal(err)
			}
		}
	})
	g, err := Open(Config{Root: e.root, Path: e.db})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	for _, name := range []string{"x.db", "sub/y.db", "missing.db", "new/dir/x.db", "rel.db", "chain.db", "lnkdir/y.db", "lnkdir/missing.db", "sub/up.db", "deep/x.db", "./x.db", "sub//y.db"} {
		for _, base := range []string{e.root, g.m.prefix} {
			in := base + "/" + name
			got, rc := callFullPathname(g, in, 513)
			want, wrc := rootvfstest.NativeFullPathname(in)
			if got != want || rc != wrc {
				t.Errorf("xFullPathname(%s) = %q, %d; native %q, %d", in, got, rc, want, wrc)
			}
		}
	}

	// Known deviation: ".." after a link is resolved lexically here, before
	// the walk, and physically by the native VFS.
	in := g.m.prefix + "/deep/../x.db"
	got, rc := callFullPathname(g, in, 513)
	want, _ := rootvfstest.NativeFullPathname(in)
	if got != g.m.prefix+"/x.db" || rc != lib.SQLITE_OK || want != g.m.prefix+"/sub/x.db" {
		t.Errorf("xFullPathname(deep/../x.db) = %q, %d; native %q; want the lexical %q and the native sub/x.db", got, rc, want, g.m.prefix+"/x.db")
	}

	// A buffer one byte too short for the name and its NUL is refused, as
	// natively.
	full := g.m.prefix + "/x.db"
	if got, rc := callFullPathname(g, full, int32(len(full)+1)); rc != lib.SQLITE_OK || got != full {
		t.Errorf("xFullPathname with an exact buffer = %q, %d", got, rc)
	}
	if _, rc := callFullPathname(g, full, int32(len(full))); rc != lib.SQLITE_CANTOPEN {
		t.Errorf("xFullPathname with a short buffer = %d, want SQLITE_CANTOPEN", rc)
	}
}

// TestVFSRefusedNames checks what each path method does with names it does
// not serve: names outside the workspace directory, main files other than
// the generation's database, and sidecars of other files.
func TestVFSRefusedNames(t *testing.T) {
	e := newEnv(t, fixture(1))
	if err := os.WriteFile(filepath.Join(e.root, "other.db"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	g, db := e.openDB(t, e.db, false, 1)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	h := traceHook(t)
	p := g.m.prefix
	outside := []string{
		filepath.Join(e.out, "exist.db"),
		filepath.Join(e.out, "missing.db"),
		filepath.Join(e.sib, "exist.db"),
		p + "/../wsb/exist.db",
		p + "/../../outside/missing.db",
		p,
		"relative.db",
	}
	const rw = lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE
	for _, name := range outside {
		for _, typ := range []int32{lib.SQLITE_OPEN_MAIN_DB, lib.SQLITE_OPEN_MAIN_JOURNAL, lib.SQLITE_OPEN_WAL, lib.SQLITE_OPEN_SUPER_JOURNAL} {
			if rc, _ := callOpen(g, name, typ|lib.SQLITE_OPEN_READONLY); rc != lib.SQLITE_AUTH {
				t.Errorf("xOpen(%s, %#x) = %d, want SQLITE_AUTH", name, typ, rc)
			}
		}
		if res, rc := callAccess(g, name, lib.SQLITE_ACCESS_EXISTS); res != 0 || rc != lib.SQLITE_OK {
			t.Errorf("xAccess(%s) = %d, %d; want 0, 0", name, res, rc)
		}
		if rc := callDelete(g, name, true); rc != lib.SQLITE_IOERR_DELETE_NOENT {
			t.Errorf("xDelete(%s) = %d, want SQLITE_IOERR_DELETE_NOENT", name, rc)
		}
		if _, rc := callFullPathname(g, name, 513); rc != lib.SQLITE_AUTH {
			t.Errorf("xFullPathname(%s) = %d, want SQLITE_AUTH", name, rc)
		}
	}
	if ops := h.list(); len(ops) != 0 {
		t.Errorf("names outside the root reached it: %q", ops)
	}

	// Directory links inside the root that lead out of it: relative,
	// absolute and dangling. Each name is in the root lexically, so the root
	// is consulted, but every method refuses it, with the same results and
	// the same root operations whether the outside target exists or not.
	for link, target := range map[string]string{
		"rel":  "../../outside",
		"abs":  e.out,
		"dang": "../../gone",
	} {
		if err := os.Symlink(target, filepath.Join(e.root, link)); err != nil {
			t.Fatal(err)
		}
	}
	type answers struct {
		open, access, del, full int32
		ops                     []string
	}
	ask := func(name string) answers {
		h.reset()
		var a answers
		a.open, _ = callOpen(g, name, lib.SQLITE_OPEN_SUPER_JOURNAL|lib.SQLITE_OPEN_READONLY)
		res, rc := callAccess(g, name, lib.SQLITE_ACCESS_EXISTS)
		a.access = res<<16 | rc
		a.del = callDelete(g, name, false)
		_, a.full = callFullPathname(g, name, 513)
		a.ops = h.list()
		return a
	}
	want := answers{open: lib.SQLITE_AUTH, access: 0, del: lib.SQLITE_IOERR_DELETE_NOENT, full: lib.SQLITE_AUTH}
	for _, link := range []string{"rel", "abs", "dang"} {
		exist := ask(p + "/" + link + "/exist.db")
		missing := ask(p + "/" + link + "/missing.db")
		for _, got := range []answers{exist, missing} {
			if got.open != want.open || got.access != want.access || got.del != want.del || got.full != want.full {
				t.Errorf("%s: xOpen %d, xAccess %#x, xDelete %d, xFullPathname %d; want %d, 0, %d, %d",
					link, got.open, got.access, got.del, got.full, want.open, want.del, want.full)
			}
		}
		// The root operations name the link, never the target.
		strip := func(ops []string) []string {
			out := make([]string, len(ops))
			for i, op := range ops {
				out[i] = strings.NewReplacer("exist.db", "*", "missing.db", "*").Replace(op)
			}
			return out
		}
		if !slices.Equal(strip(exist.ops), strip(missing.ops)) {
			t.Errorf("%s: root operations differ: %q and %q", link, exist.ops, missing.ops)
		}
	}

	for _, c := range []struct {
		name  string
		flags int32
		want  int32
	}{
		{p + "/x.db", lib.SQLITE_OPEN_MAIN_DB | lib.SQLITE_OPEN_READONLY, lib.SQLITE_OK},
		{p + "/other.db", lib.SQLITE_OPEN_MAIN_DB | lib.SQLITE_OPEN_READONLY, lib.SQLITE_AUTH},
		{p + "/other.db-journal", lib.SQLITE_OPEN_MAIN_JOURNAL | rw, lib.SQLITE_AUTH},
		{p + "/other.db-wal", lib.SQLITE_OPEN_WAL | rw, lib.SQLITE_AUTH},
		{p + "/x.db-wal", lib.SQLITE_OPEN_MAIN_JOURNAL | rw, lib.SQLITE_AUTH},
		{p + "/x.db-journal", lib.SQLITE_OPEN_WAL | rw, lib.SQLITE_AUTH},
		{p + "/x.db", lib.SQLITE_OPEN_TEMP_DB | rw, lib.SQLITE_AUTH},
		{p + "/super", lib.SQLITE_OPEN_SUPER_JOURNAL | rw, lib.SQLITE_AUTH},
		{p + "/super", lib.SQLITE_OPEN_SUPER_JOURNAL | lib.SQLITE_OPEN_READONLY, lib.SQLITE_CANTOPEN},
		{p + "/other.db", lib.SQLITE_OPEN_SUPER_JOURNAL | lib.SQLITE_OPEN_READONLY, lib.SQLITE_OK},
		// The database itself named as a journal is refused: closing the
		// descriptor again would release this process's locks on it.
		{p + "/x.db", lib.SQLITE_OPEN_SUPER_JOURNAL | lib.SQLITE_OPEN_READONLY, lib.SQLITE_PERM},
	} {
		if rc, _ := callOpen(g, c.name, c.flags); rc != c.want {
			t.Errorf("xOpen(%s, %#x) = %d, want %d", strings.TrimPrefix(c.name, p), c.flags, rc, c.want)
		}
	}
	for _, c := range []struct {
		rel string
		typ int32
	}{
		{"x.db-journal", lib.SQLITE_OPEN_MAIN_JOURNAL},
		{"x.db-wal", lib.SQLITE_OPEN_WAL},
	} {
		if rc, _ := callOpen(g, p+"/"+c.rel, c.typ|rw); rc != lib.SQLITE_OK {
			t.Errorf("xOpen(%s) = %d, want SQLITE_OK", c.rel, rc)
		}
		if err := os.Remove(filepath.Join(e.root, c.rel)); err != nil {
			t.Error(err)
		}
	}
}

// TestVFSSidecarSymlinks checks that journal and WAL files that are
// symlinks fail as they do natively, whatever their target: the last
// element of every open is never followed.
func TestVFSSidecarSymlinks(t *testing.T) {
	e := newEnv(t, fixture(3))
	if err := os.WriteFile(filepath.Join(e.root, "in.db"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	g, db := e.openDB(t, e.db, false, 1)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	const rw = lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE
	for _, target := range []string{"in.db", "missing.db", filepath.Join(e.out, "exist.db"), filepath.Join(e.out, "missing.db"), "../wsb/exist.db"} {
		for _, c := range []struct {
			suffix string
			typ    int32
		}{{"-journal", lib.SQLITE_OPEN_MAIN_JOURNAL}, {"-wal", lib.SQLITE_OPEN_WAL}} {
			link := e.db + c.suffix
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if rc, _ := callOpen(g, g.m.prefix+"/x.db"+c.suffix, c.typ|rw); rc != lib.SQLITE_CANTOPEN {
				t.Errorf("xOpen(x.db%s -> %s) = %d, want SQLITE_CANTOPEN", c.suffix, target, rc)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A write still works once the links are gone.
	if _, err := db.ExecContext(context.Background(), "INSERT INTO t (v) VALUES ('x')"); err != nil {
		t.Fatal(err)
	}
}

// TestVFSHeldParentOnce opens four connections at once on a new generation:
// the database's directory is opened through the root exactly once, and
// read transactions afterwards open no directory.
func TestVFSHeldParentOnce(t *testing.T) {
	e := newEnv(t, fixture(3))
	g, db := e.openDB(t, e.db, true, 4)
	h := traceHook(t)
	ctx := context.Background()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns []*sql.Conn
	)
	for range 4 {
		wg.Go(func() {
			c, err := db.Conn(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(conns) != 4 {
		t.Fatalf("%d connections, want 4", len(conns))
	}
	count := func(prefix string) int {
		n := 0
		for _, op := range h.list() {
			if strings.HasPrefix(op, prefix) {
				n++
			}
		}
		return n
	}
	if n := count("openparent"); n != 1 {
		t.Errorf("the directory was opened %d times, want once; hooks %q", n, h.list())
	}
	if p := g.parent.Load(); p == nil || p.dir != "." {
		t.Errorf("held parent = %+v", p)
	}
	h.reset()
	for _, c := range conns {
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 3 {
			t.Fatalf("count = %d, %v", n, err)
		}
		c.Close()
	}
	if n := count("openparent"); n != 0 {
		t.Errorf("read transactions opened a directory %d times; hooks %q", n, h.list())
	}
	if n := count("stat x.db-journal"); n == 0 {
		t.Errorf("no existence probe of the journal; hooks %q", h.list())
	}
}

// TestVFSHasMoved renames the database while a connection has it open. A
// write then fails as it does natively, with SQLITE_READONLY_DBMOVED.
func TestVFSHasMoved(t *testing.T) {
	e := newEnv(t, fixture(1))
	_, db := e.openDB(t, e.db, false, 1)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.db, filepath.Join(e.root, "y.db")); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec("INSERT INTO t (v) VALUES ('x')")
	var se *msqlite.Error
	if !errors.As(err, &se) || se.Code() != lib.SQLITE_READONLY_DBMOVED {
		t.Errorf("write after a rename = %v, want SQLITE_READONLY_DBMOVED", err)
	}
	if err := os.Rename(filepath.Join(e.root, "y.db"), e.db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t (v) VALUES ('x')"); err != nil {
		t.Errorf("write after the rename back = %v", err)
	}
}
