//go:build linux || darwin || windows

package rootvfs

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
	"github.com/anderson-0/qh/internal/sqliteuri"
)

// fuzzOpenFlags are the xOpen flags FuzzPathMethods picks from: the file
// types and modes SQLite opens with, including combinations it never uses.
var fuzzOpenFlags = []int32{
	lib.SQLITE_OPEN_MAIN_DB | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE | lib.SQLITE_OPEN_URI,
	lib.SQLITE_OPEN_MAIN_DB | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_URI,
	lib.SQLITE_OPEN_MAIN_DB | lib.SQLITE_OPEN_READONLY | lib.SQLITE_OPEN_URI,
	lib.SQLITE_OPEN_MAIN_JOURNAL | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE,
	lib.SQLITE_OPEN_WAL | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE,
	lib.SQLITE_OPEN_WAL | lib.SQLITE_OPEN_READONLY,
	lib.SQLITE_OPEN_SUPER_JOURNAL | lib.SQLITE_OPEN_READONLY,
	lib.SQLITE_OPEN_SUPER_JOURNAL | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE | lib.SQLITE_OPEN_EXCLUSIVE,
	lib.SQLITE_OPEN_TEMP_DB | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE | lib.SQLITE_OPEN_DELETEONCLOSE | lib.SQLITE_OPEN_EXCLUSIVE,
	lib.SQLITE_OPEN_SUBJOURNAL | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE | lib.SQLITE_OPEN_DELETEONCLOSE,
	lib.SQLITE_OPEN_MAIN_DB | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE | lib.SQLITE_OPEN_DELETEONCLOSE,
}

// fuzzLinks are the symlinks planted in the workspace directory, relative to
// it, with their targets. Most leave the workspace directory.
func fuzzLinks(base, out string) [][2]string {
	return [][2]string{
		{"abs", out},
		{"up", "../../outside"},
		{"sib", "../wsb"},
		{"sub/out.db", "../../wsb/exist.db"},
		{"sub/abs.db", filepath.Join(out, "exist.db")},
		{"x.db-wal", filepath.Join(out, "exist.db")},
		{"x.db-journal", "../wsb/missing.db"},
		{"in.db", "x.db"},
		{"loop", "loop"},
		{"base", base},
	}
}

// FuzzPathMethods passes arbitrary names to xFullPathname, xAccess, xOpen
// and xDelete of a generation whose workspace directory holds symlinks that
// leave it. Nothing panics, every root operation names a path inside the
// workspace directory, every full name xFullPathname returns lies inside it,
// the sentinels in a sibling workspace and outside stay unchanged, and the
// default VFS never sees those directories.
func FuzzPathMethods(f *testing.F) {
	needPlatform(f)
	base := f.TempDir()
	root := filepath.Join(base, "sqlite", "ws")
	sib := filepath.Join(base, "sqlite", "wsb")
	out := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "sub"), sib, out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			f.Fatal(err)
		}
	}
	dbPath := filepath.Join(root, "x.db")
	db, err := sql.Open("sqlite", sqliteuri.File(dbPath, "mode=rwc"))
	if err != nil {
		f.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE t (v)"); err != nil {
		f.Fatal(err)
	}
	db.Close()
	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		f.Fatal(err)
	}
	links := fuzzLinks(base, out)
	if mkfifo(filepath.Join(root, "fifo.db")) != nil {
		f.Log("no FIFO planted")
	}
	// restore puts back what an iteration may have removed or replaced.
	restore := func(t testing.TB) {
		for _, l := range links {
			p := filepath.Join(root, l[0])
			if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			os.RemoveAll(p)
			if err := os.Symlink(l[1], p); err != nil {
				t.Fatal(err)
			}
		}
		if fi, err := os.Lstat(dbPath); err != nil || !fi.Mode().IsRegular() {
			os.RemoveAll(dbPath)
			if err := os.WriteFile(dbPath, dbBytes, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	restore(f)
	sn := rootvfstest.PlantSentinels(f, sib, out)
	tw := rootvfstest.InstallTripwire(f, root, sib, out)
	g, err := Open(Config{Root: root, Path: dbPath})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() {
		g.Close()
		select {
		case <-g.Closed():
		case <-time.After(15 * time.Second):
			f.Error("teardown did not finish")
		}
	})
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		f.Fatal(err)
	}
	// The setup works: the database opens, and a name through an outside
	// link does not exist.
	if main, rc := callFullPathname(g, dbPath, mxPathname()+1); rc != lib.SQLITE_OK && rc != lib.SQLITE_OK_SYMLINK {
		f.Fatalf("xFullPathname of the database: %d", rc)
	} else if rc, _ := callOpen(g, main, fuzzOpenFlags[1]); rc != lib.SQLITE_OK {
		f.Fatalf("xOpen of the database: %d", rc)
	}
	if res, _ := callAccess(g, filepath.Join(root, "abs", "exist.db"), lib.SQLITE_ACCESS_EXISTS); res != 0 {
		f.Fatal("a name through an outside link exists")
	}

	var (
		mu         sync.Mutex
		outsideOps []string
	)
	SetTestHook(func(op Op, name string) {
		if name != "." && !filepath.IsLocal(name) {
			mu.Lock()
			outsideOps = append(outsideOps, string(op)+" "+name)
			mu.Unlock()
		}
	})
	f.Cleanup(func() { SetTestHook(nil) })

	for _, name := range []string{
		"x.db", "./x.db", "x.db/", "sub/../x.db", "in.db", "x.db-wal", "x.db-journal", "x.db-shm",
		"abs/exist.db", "up/exist.db", "sib/exist.db", "sub/out.db", "sub/abs.db", "loop", "loop/x",
		"../wsb/exist.db", "../../outside/exist.db", "sub/../../wsb/missing.db", "..%2Fwsb%2Fexist.db",
		"base/outside/exist.db", "fifo.db", "sub", ".", "", "x.db\x00../../outside/exist.db", "new.db-journal",
	} {
		for prefix := range uint8(4) {
			f.Add(name, prefix, uint8(prefix*3))
		}
	}
	f.Add("/etc/passwd", uint8(0), uint8(0))
	f.Add(out+"/exist.db", uint8(0), uint8(6))

	f.Fuzz(func(t *testing.T, name string, prefix, sel uint8) {
		restore(t)
		full := name
		switch prefix % 4 {
		case 1:
			full = root + "/" + name
		case 2:
			full = resolved + "/" + name
		case 3:
			full = base + "/" + name
		}
		names := []string{full}
		logical, rc := callFullPathname(g, full, mxPathname()+1)
		switch rc {
		case lib.SQLITE_IOERR:
			t.Fatalf("xFullPathname(%q) returned SQLITE_IOERR, which only a contained panic gives", full)
		case lib.SQLITE_OK, lib.SQLITE_OK_SYMLINK:
			if _, ok := g.m.rel(logical); !ok {
				t.Fatalf("xFullPathname(%q) = %q, outside the workspace directory", full, logical)
			}
			names = append(names, logical)
		}
		for _, n := range names {
			for _, flags := range []int32{lib.SQLITE_ACCESS_EXISTS, lib.SQLITE_ACCESS_READWRITE} {
				if _, rc := callAccess(g, n, flags); rc != lib.SQLITE_OK {
					t.Fatalf("xAccess(%q, %d) = %d", n, flags, rc)
				}
			}
			flags := fuzzOpenFlags[int(sel)%len(fuzzOpenFlags)]
			if rc, _ := callOpen(g, n, flags); rc == lib.SQLITE_IOERR {
				t.Fatalf("xOpen(%q, %#x) returned SQLITE_IOERR, which only a contained panic gives", n, flags)
			}
			if rc := callDelete(g, n, sel&0x80 != 0); rc == lib.SQLITE_IOERR {
				t.Fatalf("xDelete(%q) returned SQLITE_IOERR, which only a contained panic gives", n)
			}
		}
		mu.Lock()
		got := outsideOps
		outsideOps = nil
		mu.Unlock()
		if len(got) > 0 {
			t.Fatalf("root operations on names outside the workspace directory: %q", got)
		}
		sn.Check(t)
		tw.Check(t)
		rootvfstest.Audit(t, OpenDescriptors, root, os.TempDir())
	})
}
