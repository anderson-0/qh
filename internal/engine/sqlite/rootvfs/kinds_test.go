//go:build linux || darwin

package rootvfs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	lib "modernc.org/sqlite/lib"
)

func init() {
	mkfifo = func(path string) error { return unix.Mkfifo(path, 0o644) }
}

// kindGuard bounds every step that could block on a special file.
const kindGuard = 15 * time.Second

// shortBase returns a new directory with a short path, for Unix socket
// names, removed at the end of the test.
func shortBase(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qhk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// mksock creates a Unix socket file at path.
func mksock(path string) error {
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	return syscall.Bind(fd, &syscall.SockaddrUnix{Name: path})
}

// fileKinds plants each file kind that the VFS refuses at path.
var fileKinds = []struct {
	name  string
	plant func(t *testing.T, path string)
}{
	{"fifo", func(t *testing.T, path string) {
		if err := mkfifo(path); err != nil {
			t.Fatal(err)
		}
	}},
	{"socket", func(t *testing.T, path string) {
		if err := mksock(path); err != nil {
			t.Fatal(err)
		}
	}},
	{"directory", func(t *testing.T, path string) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}},
	{"two links", func(t *testing.T, path string) {
		// A copy of a database, or journal bytes, with a second name.
		other := path + ".link"
		if err := os.WriteFile(other, []byte("SQLite format 3\x00"+string(make([]byte, 4080))), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(other, path); err != nil {
			t.Fatal(err)
		}
	}},
}

// TestKindsRefused checks that each file kind other than a regular file
// with one link is refused with SQLITE_PERM, as the database and as its
// journal or WAL file, and that no open blocks.
func TestKindsRefused(t *testing.T) {
	for _, k := range fileKinds {
		for _, ro := range []bool{false, true} {
			mode := "rw"
			if ro {
				mode = "ro"
			}
			t.Run(k.name+"/main/"+mode, func(t *testing.T) {
				e := newEnvIn(t, shortBase(t), func(t *testing.T, e *env) { k.plant(t, e.db) })
				_, db := e.openDB(t, e.db, ro, 1)
				var err error
				withTimeout(t, kindGuard, "Ping", func() { err = db.Ping() })
				if sqliteCode(err) != lib.SQLITE_PERM {
					t.Errorf("Ping = %v, want SQLITE_PERM", err)
				}
			})
			for _, suffix := range []string{"-journal", "-wal"} {
				t.Run(k.name+"/"+suffix[1:]+"/"+mode, func(t *testing.T) {
					e := newEnvIn(t, shortBase(t), func(t *testing.T, e *env) {
						fixture(3)(t, e)
						k.plant(t, e.db+suffix)
					})
					_, db := e.openDB(t, e.db, ro, 1)
					var err error
					withTimeout(t, kindGuard, "query", func() {
						var n int
						err = db.QueryRow("SELECT count(*) FROM t").Scan(&n)
					})
					if sqliteCode(err) != lib.SQLITE_PERM {
						t.Errorf("query = %v, want SQLITE_PERM", err)
					}
				})
			}
		}
	}
}

// TestKindsIntermediateFIFO checks that a FIFO where a directory should be
// fails without blocking, in the walk, in an open and as a directory to
// sync.
func TestKindsIntermediateFIFO(t *testing.T) {
	e := newEnvIn(t, shortBase(t), func(t *testing.T, e *env) {
		fixture(1)(t, e)
		if err := mkfifo(filepath.Join(e.root, "fifo")); err != nil {
			t.Fatal(err)
		}
	})

	_, db := e.openDB(t, filepath.Join(e.root, "fifo", "x.db"), false, 1)
	var err error
	withTimeout(t, kindGuard, "Ping", func() { err = db.Ping() })
	if sqliteCode(err) != lib.SQLITE_CANTOPEN {
		t.Errorf("Ping through a FIFO = %v, want SQLITE_CANTOPEN", err)
	}

	g, db := e.openDB(t, e.db, false, 1)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	p := g.m.prefix
	withTimeout(t, kindGuard, "path methods", func() {
		if rc, _ := callOpen(g, p+"/fifo/x.db", lib.SQLITE_OPEN_SUPER_JOURNAL|lib.SQLITE_OPEN_READONLY); rc != lib.SQLITE_CANTOPEN {
			t.Errorf("xOpen(fifo/x.db) = %d, want SQLITE_CANTOPEN", rc)
		}
		if res, rc := callAccess(g, p+"/fifo/x.db", lib.SQLITE_ACCESS_EXISTS); res != 0 || rc != lib.SQLITE_OK {
			t.Errorf("xAccess(fifo/x.db) = %d, %d; want 0, 0", res, rc)
		}
		if rc := callDelete(g, p+"/fifo/x.db", true); rc != lib.SQLITE_IOERR_DELETE {
			t.Errorf("xDelete(fifo/x.db) = %d, want SQLITE_IOERR_DELETE", rc)
		}
		// The directory sync of a file whose directory became a FIFO.
		g.syncDir("fifo")
	})
}

// TestKindsHeldParentSwap replaces the workspace directory's database with
// a FIFO after the held parent is open: later opens through the held parent
// refuse it without blocking.
func TestKindsHeldParentSwap(t *testing.T) {
	e := newEnvIn(t, shortBase(t), fixture(1))
	g, db := e.openDB(t, e.db, false, 2)
	c, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if g.parent.Load() == nil {
		t.Fatal("no held parent after the first open")
	}
	if err := os.Rename(e.db, e.db+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := mkfifo(e.db); err != nil {
		t.Fatal(err)
	}
	withTimeout(t, kindGuard, "second connection", func() {
		c2, err := db.Conn(t.Context())
		if err == nil {
			c2.Close()
		}
		if sqliteCode(err) != lib.SQLITE_PERM {
			t.Errorf("second connection = %v, want SQLITE_PERM", err)
		}
	})
}
