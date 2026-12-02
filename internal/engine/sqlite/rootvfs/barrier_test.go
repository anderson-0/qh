//go:build linux || darwin

package rootvfs

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	lib "modernc.org/sqlite/lib"
)

// The tests in this file change the tree at a barrier: the test hook runs
// the change just before the VFS performs one root operation on one name,
// and the operation then runs on the changed tree.

// atBarrier runs change the first time the VFS reaches op on the
// root-relative name, just before the operation, and reports whether it
// ran. change runs inside an SQLite call, so it reports failures with
// t.Error.
func atBarrier(t *testing.T, op Op, name string, change func()) *atomic.Bool {
	t.Helper()
	ran := &atomic.Bool{}
	SetTestHook(func(o Op, n string) {
		if o == op && n == name && ran.CompareAndSwap(false, true) {
			change()
		}
	})
	t.Cleanup(func() { SetTestHook(nil) })
	return ran
}

// moveAside renames path to path+".moved", or reports the failure.
func moveAside(t *testing.T, path string) {
	t.Helper()
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Error(err)
	}
}

// symlink creates a symlink, or reports the failure.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Error(err)
	}
}

// checkDB opens path, which must lie in the env's workspace directory,
// read-only through a new generation, and checks that t holds rows rows and
// that integrity_check is ok.
func (e *env) checkDB(t *testing.T, path string, rows int) {
	t.Helper()
	_, db := e.openDB(t, path, true, 1)
	n, ic := countAndCheck(t, db)
	if n != rows || ic != "ok" {
		t.Errorf("%s: %d rows, integrity %q; want %d rows, ok", path, n, ic, rows)
	}
	db.Close()
}

// TestBarrierMainSwap replaces the database with a symlink out of the
// workspace directory at each barrier on the main file, at the first open
// and at pool growth. The link leads to an existing file in one run and to
// a missing one in the other, and both runs fail with the same error.
// Before the walk the link is refused as outside; after it, the open
// refuses a link as the last element, as natively.
func TestBarrierMainSwap(t *testing.T) {
	ctx := context.Background()
	for _, b := range []struct {
		op   Op
		want int
	}{
		{OpConnect, lib.SQLITE_AUTH},
		{OpLstat, lib.SQLITE_AUTH},
		{OpFullPathEnd, lib.SQLITE_CANTOPEN},
		{OpOpenFile, lib.SQLITE_CANTOPEN},
	} {
		for _, when := range []string{"first", "growth"} {
			t.Run(string(b.op)+"/"+when, func(t *testing.T) {
				var texts []string
				for _, target := range []string{"exist.db", "missing.db"} {
					e := newEnv(t, fixture(3))
					_, db := e.openDB(t, e.db, false, 4)
					if when == "growth" {
						for range 3 {
							c, err := db.Conn(ctx)
							if err != nil {
								t.Fatal(err)
							}
							defer c.Close()
						}
					}
					ran := atBarrier(t, b.op, "x.db", func() {
						moveAside(t, e.db)
						symlink(t, filepath.Join(e.out, target), e.db)
					})
					c, err := db.Conn(ctx)
					if err == nil {
						var n int
						err = c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
						c.Close()
					}
					SetTestHook(nil)
					if !ran.Load() {
						t.Fatalf("%s: the barrier was never reached", target)
					}
					if sqliteCode(err) != b.want {
						t.Errorf("%s: %v, want code %d", target, err, b.want)
					}
					if err != nil {
						texts = append(texts, err.Error())
					}
					e.checkDB(t, e.db+".moved", 3)
				}
				if len(texts) == 2 && texts[0] != texts[1] {
					t.Errorf("errors differ: %q and %q", texts[0], texts[1])
				}
			})
		}
	}
}

// parentEnv creates d/x.db, the database under test, with 3 rows, and
// other/x.db with 1 row, both in rollback mode or both in WAL mode.
func parentEnv(t *testing.T, wal bool) *env {
	t.Helper()
	return newEnv(t, func(t *testing.T, e *env) {
		for _, c := range []struct {
			dir  string
			rows int
		}{{"d", 3}, {"other", 1}} {
			dir := filepath.Join(e.root, c.dir)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if wal {
				walDB(t, filepath.Join(dir, "x.db"), c.rows)
			} else {
				fixture(c.rows)(t, &env{db: filepath.Join(dir, "x.db")})
			}
		}
		e.db = filepath.Join(e.root, "d", "x.db")
	})
}

// TestBarrierParentSwap changes the database's directory at each root
// operation that reaches it: the directory becomes a symlink out of the
// workspace directory, or is renamed and another directory of the
// workspace takes its name.
//
// Before the first open holds the directory, the walk and the open follow
// the name: a link out is refused and the other directory's database is
// opened. Once the directory is held, later opens of the database, its
// journal, WAL and shared-memory files, its journal delete and its
// directory sync stay beside the open file, whatever the name now leads
// to. A later walk that leaves the workspace directory is still refused.
//
// The open hooks run after the open has picked its directory, so the
// journal and WAL rows also swap at the existence probe SQLite makes just
// before the open.
func TestBarrierParentSwap(t *testing.T) {
	ctx := context.Background()
	type step struct {
		name string
		wal  bool
		op   Op
		at   string // root-relative name at the barrier
		// run runs the operation that reaches the barrier on a pool whose
		// first connection is open, or on a new pool when first is set.
		first bool
		// follows is set when the barrier comes before the directory is
		// held, so the operation follows the changed name.
		follows bool
		// walks is set when the operation walks the name again after the
		// directory is held: a link out is refused there.
		walks bool
		run   func(t *testing.T, db *sql.DB) error
		rows  int // rows in d/x.db afterwards, when it stays in use
	}
	read := func(t *testing.T, db *sql.DB) error {
		var n int
		return db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
	}
	write := func(t *testing.T, db *sql.DB) error {
		_, err := db.ExecContext(ctx, "INSERT INTO t (v) VALUES ('new')")
		return err
	}
	// grow reads through a second connection while the first is held.
	grow := func(t *testing.T, db *sql.DB) error {
		hold, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Close()
		c, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		var n int
		return c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
	}
	// growHeld is grow, and fails unless the second connection reads the
	// database under test, the one beside the held directory.
	growHeld := func(t *testing.T, db *sql.DB) error {
		hold, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Close()
		c, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
			return err
		}
		if n != 3 {
			return fmt.Errorf("the second connection read %d rows, want the 3 of the open database", n)
		}
		return nil
	}
	steps := []step{
		{name: "walk", op: OpLstat, at: "d", first: true, follows: true, run: read},
		{name: "main open", op: OpOpenParent, at: "d", first: true, follows: true, run: read},
		{name: "main open at growth", op: OpLstat, at: "d", walks: true, run: growHeld, rows: 3},
		{name: "journal create", op: OpOpenFile, at: "d/x.db-journal", run: write, rows: 4},
		{name: "journal probe", op: OpStat, at: "d/x.db-journal", run: write, rows: 4},
		{name: "journal delete", op: OpUnlink, at: "d/x.db-journal", run: write, rows: 4},
		{name: "directory sync", op: OpDirSync, at: "d", run: write, rows: 4},
		{name: "wal open", wal: true, op: OpOpenFile, at: "d/x.db-wal", run: grow, rows: 3},
		{name: "wal probe", wal: true, op: OpStat, at: "d/x.db-wal", run: grow, rows: 3},
		{name: "shm open", wal: true, op: OpShmOpen, at: "d/x.db-shm", first: true, run: read, rows: 3},
	}
	for _, s := range steps {
		for _, swap := range []string{"outside", "outside missing", "renamed"} {
			t.Run(s.name+"/"+swap, func(t *testing.T) {
				e := parentEnv(t, s.wal)
				d := filepath.Dir(e.db)
				_, db := e.openDB(t, e.db, false, 2)
				if !s.first {
					if err := read(t, db); err != nil {
						t.Fatal(err)
					}
				}
				ran := atBarrier(t, s.op, s.at, func() {
					moveAside(t, d)
					switch swap {
					case "outside":
						symlink(t, filepath.Join(e.out, "existdir"), d)
					case "outside missing":
						symlink(t, filepath.Join(e.out, "missing.db"), d)
					case "renamed":
						if err := os.Rename(filepath.Join(e.root, "other"), d); err != nil {
							t.Error(err)
						}
					}
				})
				err := s.run(t, db)
				SetTestHook(nil)
				if !ran.Load() {
					t.Fatal("the barrier was never reached")
				}
				switch {
				case (s.follows || s.walks) && swap != "renamed":
					// The name leads out of the workspace directory.
					if sqliteCode(err) != lib.SQLITE_AUTH {
						t.Errorf("%v, want SQLITE_AUTH", err)
					}
				case s.follows:
					// The name leads to the other database, which is
					// opened.
					if err != nil {
						t.Fatal(err)
					}
					var n int
					if err := db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 1 {
						t.Errorf("the open read %d rows, %v; want the other database's 1", n, err)
					}
				default:
					if err != nil {
						t.Errorf("%v, want the operation to work beside the open file", err)
					}
				}
				db.Close()
				// The database under test is intact where it now lives,
				// and the other database was not written.
				rows := s.rows
				if rows == 0 {
					rows = 3
				}
				if swap == "renamed" && !s.follows {
					for _, sfx := range []string{"-journal", "-wal", "-shm"} {
						if _, err := os.Lstat(filepath.Join(d, "x.db"+sfx)); err == nil {
							t.Errorf("x.db%s was created in the directory that took the name", sfx)
						}
					}
				}
				e.checkDB(t, filepath.Join(e.root, "d.moved", "x.db"), rows)
				if swap == "renamed" {
					e.checkDB(t, filepath.Join(d, "x.db"), 1)
				}
			})
		}
	}
}

// sidecarKind is something other than a regular file with one link that
// can sit at a journal, WAL or shared-memory file's name.
type sidecarKind struct {
	name  string
	link  bool // a symlink, which every open refuses as its last element
	dir   bool // a directory, which no delete removes
	plant func(t *testing.T, e *env, path string)
}

var sidecarKinds = []sidecarKind{
	{name: "outside link", link: true, plant: func(t *testing.T, e *env, path string) {
		symlink(t, filepath.Join(e.out, "exist.db"), path)
	}},
	{name: "outside missing link", link: true, plant: func(t *testing.T, e *env, path string) {
		symlink(t, filepath.Join(e.out, "missing.db"), path)
	}},
	{name: "fifo", plant: func(t *testing.T, e *env, path string) {
		if err := mkfifo(path); err != nil {
			t.Error(err)
		}
	}},
	{name: "directory", dir: true, plant: func(t *testing.T, e *env, path string) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(path, "inner"), []byte("inner"), 0o644); err != nil {
			t.Error(err)
		}
	}},
	{name: "empty directory", dir: true, plant: func(t *testing.T, e *env, path string) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Error(err)
		}
	}},
	{name: "hard link", plant: func(t *testing.T, e *env, path string) {
		if err := os.WriteFile(path+".link", []byte("SQLite format 3\x00"+string(make([]byte, 4080))), 0o644); err != nil {
			t.Error(err)
		}
		if err := os.Link(path+".link", path); err != nil {
			t.Error(err)
		}
	}},
}

// TestBarrierSidecars plants each sidecar kind at the database's journal,
// WAL and shared-memory names, beforehand or at the barrier where SQLite
// creates, opens or deletes the file, and swaps the live WAL file's name
// for it before a checkpoint.
//
// Opens refuse every kind: a symlink with SQLITE_CANTOPEN, whatever its
// target, as natively, and the others with SQLITE_PERM. A delete removes a
// link or a FIFO, never a link's target, and fails on a directory without
// removing it. Each transaction either completes or fails, and the database
// is intact afterwards.
func TestBarrierSidecars(t *testing.T) {
	ctx := context.Background()
	write := func(db *sql.DB) error {
		_, err := db.ExecContext(ctx, "INSERT INTO t (v) VALUES ('new')")
		return err
	}
	read := func(db *sql.DB) error {
		var n int
		return db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
	}
	// refused is the result of an open of each kind.
	refused := func(k sidecarKind) int {
		if k.link {
			return lib.SQLITE_CANTOPEN
		}
		return lib.SQLITE_PERM
	}
	// deleted is the result of a delete of each kind.
	deleted := func(k sidecarKind) int {
		if k.dir {
			return lib.SQLITE_IOERR
		}
		return 0
	}
	type moment struct {
		name   string
		suffix string
		wal    bool
		// at is the barrier where the kind is planted; with no op, the
		// kind is planted before the pool opens.
		op Op
		// live is set when the kind takes the place of the live file,
		// which moves aside to <name>.live first.
		live bool
		// direct is set when run calls plant itself, between two
		// statements, instead of at a barrier.
		direct bool
		run    func(t *testing.T, db *sql.DB, plant func()) error
		want   func(k sidecarKind) int
		rows   int // rows in the database afterwards
	}
	moments := []moment{
		{name: "journal before", suffix: "-journal", run: func(t *testing.T, db *sql.DB, _ func()) error { return write(db) }, want: refused, rows: 3},
		{name: "journal create", suffix: "-journal", op: OpOpenFile, run: func(t *testing.T, db *sql.DB, _ func()) error { return write(db) }, want: refused, rows: 3},
		{name: "journal delete", suffix: "-journal", op: OpUnlink, live: true, run: func(t *testing.T, db *sql.DB, _ func()) error { return write(db) }, want: deleted, rows: 4},
		{name: "wal before", suffix: "-wal", wal: true, run: func(t *testing.T, db *sql.DB, _ func()) error { return read(db) }, want: refused, rows: 3},
		{name: "wal open", suffix: "-wal", wal: true, op: OpOpenFile, run: func(t *testing.T, db *sql.DB, _ func()) error { return read(db) }, want: refused, rows: 3},
		// The checkpoint works through the open WAL descriptor and makes no
		// root operation, so the name changes just before it. The planted
		// entry is deleted when the last connection closes.
		{name: "wal checkpoint", suffix: "-wal", wal: true, direct: true, live: true, run: func(t *testing.T, db *sql.DB, plant func()) error {
			if err := write(db); err != nil {
				t.Fatal(err)
			}
			plant()
			_, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
			return err
		}, want: func(sidecarKind) int { return 0 }, rows: 4},
		{name: "wal delete", suffix: "-wal", wal: true, op: OpUnlink, live: true, run: func(t *testing.T, db *sql.DB, _ func()) error {
			if err := write(db); err != nil {
				t.Fatal(err)
			}
			return db.Close()
		}, want: func(sidecarKind) int { return 0 }, rows: 4},
		{name: "shm before", suffix: "-shm", wal: true, run: func(t *testing.T, db *sql.DB, _ func()) error { return read(db) }, want: refused, rows: 3},
		{name: "shm open", suffix: "-shm", wal: true, op: OpShmOpen, run: func(t *testing.T, db *sql.DB, _ func()) error { return read(db) }, want: refused, rows: 3},
		{name: "shm delete", suffix: "-shm", wal: true, op: OpUnlink, live: true, run: func(t *testing.T, db *sql.DB, _ func()) error {
			if err := write(db); err != nil {
				t.Fatal(err)
			}
			return db.Close()
		}, want: func(sidecarKind) int { return 0 }, rows: 4},
	}
	for _, m := range moments {
		for _, k := range sidecarKinds {
			t.Run(m.name+"/"+k.name, func(t *testing.T) {
				setup := fixture(3)
				if m.wal {
					setup = walFixture(3)
				}
				e := newEnv(t, setup)
				path := e.db + m.suffix
				plant := func() {
					if m.live {
						if err := os.Rename(path, path+".live"); err != nil {
							t.Error(err)
						}
					}
					k.plant(t, e, path)
				}
				var ran *atomic.Bool
				switch {
				case m.direct:
					ran = &atomic.Bool{}
					inner := plant
					plant = func() { ran.Store(true); inner() }
				case m.op == "":
					plant()
				default:
					ran = atBarrier(t, m.op, "x.db"+m.suffix, plant)
				}
				_, db := e.openDB(t, e.db, false, 1)
				var err error
				withTimeout(t, kindGuard, m.name, func() { err = m.run(t, db, plant) })
				SetTestHook(nil)
				if ran != nil && !ran.Load() {
					t.Fatal("the kind was never planted")
				}
				if got, want := sqliteCode(err), m.want(k); got != want && !(want == 0 && err == nil) {
					t.Errorf("%s: %v, want code %d", m.name, err, want)
				}
				db.Close()

				// What was planted is still there, unless a delete removed
				// it, and so is everything a link leads to.
				fi, lerr := os.Lstat(path)
				removed := (m.op == OpUnlink || m.direct) && !k.dir
				switch {
				case removed && lerr == nil:
					t.Errorf("%s is still there after the delete: %v", k.name, fi.Mode())
				case !removed && lerr != nil:
					t.Errorf("%s is gone: %v", k.name, lerr)
				}
				if k.name == "hard link" {
					if _, err := os.Stat(path + ".link"); err != nil {
						t.Errorf("the other name of the hard link: %v", err)
					}
				}
				for _, p := range []string{path, path + ".link", path + ".live"} {
					if err := os.RemoveAll(p); err != nil {
						t.Fatal(err)
					}
				}
				e.checkDB(t, e.db, m.rows)
			})
		}
	}
}
