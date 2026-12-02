//go:build linux || darwin

package rootvfs

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
	"github.com/anderson-0/qh/internal/sqliteuri"
)

// shmLong skips t unless QH_ROOTVFS_LONG=1 is set, and in -short.
func shmLong(t *testing.T) {
	t.Helper()
	if os.Getenv("QH_ROOTVFS_LONG") != "1" || testing.Short() {
		t.Skip("long test; set QH_ROOTVFS_LONG=1")
	}
}

// walFixture creates root/x.db in WAL mode with a table t holding rows rows.
// The native connection closes at the end, which checkpoints and removes the
// -wal and -shm files.
func walFixture(rows int) func(t *testing.T, e *env) {
	return func(t *testing.T, e *env) {
		walDB(t, e.db, rows)
	}
}

// walDB creates path in WAL mode with a table t holding rows rows.
func walDB(t *testing.T, path string, rows int) {
	t.Helper()
	nativeExec(t, path, "PRAGMA journal_mode=WAL", "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < "+strconv.Itoa(rows)+") INSERT INTO t (v) SELECT 'row ' || i FROM c")
}

// probeShm returns what another process sees on the -shm file's lock bytes
// 120 to 128: "-" for no lock, "R" for a read lock and "W" for a write lock.
func probeShm(t *testing.T, db string) string {
	t.Helper()
	lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActProbe, File: db + "-shm", Ranges: rootvfstest.ShmLockRanges})
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "locks ") {
		t.Fatalf("probe: %q", lines)
	}
	return strings.TrimPrefix(lines[0], "locks ")
}

// countAndCheck returns count(*) of t and the result of integrity_check.
func countAndCheck(t *testing.T, db *sql.DB) (int, string) {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	var ic string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ic); err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	return n, ic
}

// TestShmLockBytes compares the -shm lock bytes another process sees while
// this VFS reads and writes with what it sees while the native VFS does, and
// checks WAL write exclusion against a native process in both directions.
func TestShmLockBytes(t *testing.T) {
	e := newEnv(t, walFixture(3))
	nat := filepath.Join(t.TempDir(), "n.db")
	walDB(t, nat, 3)
	ndb, err := sql.Open("sqlite", sqliteuri.File(nat, queryRW))
	if err != nil {
		t.Fatal(err)
	}
	defer ndb.Close()
	ndb.SetMaxOpenConns(1)
	_, rdb := e.openDB(t, e.db, false, 1)

	// Slot 0 is the write lock (120), slot 3 the first read mark (123); the
	// dead-man switch (128) is held while the file is open.
	want := map[string]string{
		"read":  "- - - R - - - - R",
		"write": "W - - R - - - - R",
	}
	ctx := context.Background()
	for _, lock := range []string{"read", "write"} {
		for _, side := range []struct {
			name string
			db   *sql.DB
			path string
		}{{"native", ndb, nat}, {"rooted", rdb, e.db}} {
			c, err := side.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if lock == "read" {
				holdLock(t, c, "shared")
			} else {
				holdLock(t, c, "reserved")
			}
			if got := probeShm(t, side.path); got != want[lock] {
				t.Errorf("%s %s: another process sees %q, want %q", side.name, lock, got, want[lock])
			}
			if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			c.Close()
		}
	}
	if got := probeShm(t, e.db); got != "- - - - - - - - R" {
		t.Errorf("between transactions another process sees %q, want only the dead-man switch", got)
	}

	c, err := rdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "immediate"})
	if line := h.Line(t); line != "ready" {
		t.Fatalf("helper: %q", line)
	}
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); sqliteCode(err) != lib.SQLITE_BUSY {
		t.Errorf("BEGIN IMMEDIATE beside a native writer = %v, want SQLITE_BUSY", err)
		c.ExecContext(ctx, "ROLLBACK")
	}
	h.Wait(t)
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "immediate"}); len(lines) != 1 || lines[0] != "rc 5" {
		t.Errorf("native BEGIN IMMEDIATE beside this VFS's writer: %q, want rc 5", lines)
	}
	if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

// TestShmInProcess checks the lock slots between connections of this
// process, which share one -shm descriptor: a writer excludes a second
// writer of the same generation and of another one, while readers share
// their read marks and see a consistent snapshot.
func TestShmInProcess(t *testing.T) {
	e := newEnv(t, walFixture(3))
	ctx := context.Background()
	_, dbA := e.openDB(t, e.db, false, 2)
	_, dbB := e.openDB(t, e.db, false, 1)
	_, dbR := e.openDB(t, e.db, true, 2)

	w, err := dbA.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ExecContext(ctx, "INSERT INTO t (v) VALUES ('w')"); err != nil {
		t.Fatal(err)
	}
	for name, db := range map[string]*sql.DB{"same generation": dbA, "other generation": dbB} {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); sqliteCode(err) != lib.SQLITE_BUSY {
			t.Errorf("%s: second writer = %v, want SQLITE_BUSY", name, err)
			c.ExecContext(ctx, "ROLLBACK")
		}
		c.Close()
	}
	readers := make([]*sql.Conn, 2)
	for i := range readers {
		if readers[i], err = dbR.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		defer readers[i].Close()
		holdLock(t, readers[i], "shared")
	}
	if _, err := w.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	// Both readers share the first read mark (123). Its lock stays until the
	// last of them ends its transaction.
	wantMarks := []string{"- - - R - - - - R", "- - - - - - - - R"}
	for i, r := range readers {
		var n int
		if err := r.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 3 {
			t.Errorf("reader %d in its snapshot sees %d, %v; want 3", i, n, err)
		}
		if _, err := r.ExecContext(ctx, "COMMIT"); err != nil {
			t.Fatal(err)
		}
		if got := probeShm(t, e.db); got != wantMarks[i] {
			t.Errorf("after reader %d ended, another process sees %q, want %q", i, got, wantMarks[i])
		}
		r.Close()
	}
	if n, ic := countAndCheck(t, dbR); n != 4 || ic != "ok" {
		t.Errorf("after the commit: count %d, integrity %q", n, ic)
	}
}

// goTB is a testing.TB for helpers called off the test's goroutine, where
// FailNow must not run: Fatal and Fatalf record the failure and end only the
// calling goroutine, so its deferred calls still run.
type goTB struct{ testing.TB }

func (g goTB) Fatal(args ...any) {
	g.Helper()
	g.Error(args...)
	runtime.Goexit()
}

func (g goTB) Fatalf(format string, args ...any) {
	g.Helper()
	g.Errorf(format, args...)
	runtime.Goexit()
}

// retryBusyLimit bounds how long retryBusy retries.
const retryBusyLimit = 30 * time.Second

// retryBusy runs f until it returns something other than SQLITE_BUSY or
// SQLITE_LOCKED. After retryBusyLimit it gives up and returns an error that
// wraps the last one, so callers fail instead of hanging.
func retryBusy(f func() error) error {
	deadline := time.Now().Add(retryBusyLimit)
	for {
		err := f()
		if c := sqliteCode(err); c != lib.SQLITE_BUSY && c != lib.SQLITE_LOCKED {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still busy after %v: %w", retryBusyLimit, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestWALConcurrency runs rooted writers (pool 4) and readers (pool 4)
// beside a native writer process, native readers and checkpoints from both
// sides. Reads never go backwards, every commit lands, and the database
// checks out. BUSY after the busy timeout is retried by the caller, as it is
// natively under heavy contention. QH_ROOTVFS_LONG=1 runs 1000 commits per
// side; the default is 50.
func TestWALConcurrency(t *testing.T) {
	const initial = 100
	commits := 50
	if os.Getenv("QH_ROOTVFS_LONG") == "1" && !testing.Short() {
		commits = 1000
	}
	e := newEnv(t, walFixture(initial))
	_, rw := e.openDB(t, e.db, false, 4)
	_, ro := e.openDB(t, e.db, true, 4)
	ctx := context.Background()

	native := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: commits, Busy: 5 * time.Second, Retry: true})

	var (
		wg      sync.WaitGroup
		done    atomic.Bool
		writers sync.WaitGroup
	)
	errc := make(chan error, 64)
	fail := func(format string, args ...any) {
		select {
		case errc <- fmt.Errorf(format, args...):
		default:
		}
	}

	// Rooted writers.
	for w := range 4 {
		n := commits / 4
		if w < commits%4 {
			n++
		}
		writers.Go(func() {
			for range n {
				err := retryBusy(func() error {
					_, err := rw.ExecContext(ctx, "INSERT INTO t (v) VALUES ('rooted')")
					return err
				})
				if err != nil {
					fail("rooted write: %v", err)
					return
				}
			}
		})
	}
	// Rooted readers: counts never go backwards.
	for range 4 {
		wg.Go(func() {
			last := 0
			for !done.Load() {
				var n int
				err := retryBusy(func() error { return ro.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n) })
				if err != nil {
					fail("rooted read: %v", err)
					return
				}
				if n < last {
					fail("rooted read went back from %d to %d", last, n)
					return
				}
				last = n
			}
		})
	}
	// Rooted checkpoints, PASSIVE and TRUNCATE.
	wg.Go(func() {
		for i := 0; !done.Load(); i++ {
			mode := "PASSIVE"
			if i%3 == 2 {
				mode = "TRUNCATE"
			}
			var busy, log, ckpt int
			err := retryBusy(func() error {
				return rw.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &log, &ckpt)
			})
			if err != nil {
				fail("rooted checkpoint %s: %v", mode, err)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	// Native checkpoints and readers, each in a process of its own.
	wg.Go(func() {
		gt := goTB{t}
		for i := 0; !done.Load(); i++ {
			mode := "TRUNCATE"
			if i%2 == 1 {
				mode = "PASSIVE"
			}
			lines := rootvfstest.RunHelper(gt, rootvfstest.Script{Action: rootvfstest.ActCheckpoint, DB: e.db, Mode: mode, Busy: 5 * time.Second})
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "checkpoint ") {
				fail("native checkpoint %s: %q", mode, lines)
				return
			}
			h := rootvfstest.StartHelper(gt, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "shared", Busy: 5 * time.Second})
			if line := h.Line(gt); line != "ready" {
				fail("native reader: %q", line)
				return
			}
			time.Sleep(2 * time.Millisecond)
			h.Release(gt)
			if rest := h.Wait(gt); len(rest) != 1 || rest[0] != "done" {
				fail("native reader: %q", rest)
				return
			}
		}
	})

	writers.Wait()
	if lines := native.Wait(t); len(lines) != 1 || lines[0] != "done "+strconv.Itoa(commits) {
		t.Errorf("native writer: %q", lines)
	}
	done.Store(true)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
	if _, err := rw.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Error(err)
	}
	if n, ic := countAndCheck(t, rw); n != initial+2*commits || ic != "ok" {
		t.Errorf("count %d, integrity %q; want %d, ok", n, ic, initial+2*commits)
	}
}

// TestShmReadOnly reads a database whose WAL holds frames no checkpoint
// copied (its writer was killed), with the database, -wal and -shm files
// all mode 0444: the read-only connection opens the -shm read-only, as
// natively, and sees the same rows.
func TestShmReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file modes do not bind root; run as a regular user")
	}
	const rows = 5 + 30
	var nativeCount int
	var nativeCheck string
	e := newEnv(t, func(t *testing.T, e *env) {
		walDB(t, e.db, 5)
		// A native reader keeps the database open, so the writer's close
		// neither checkpoints nor removes the WAL, then dies.
		holder := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "shared"})
		if line := holder.Line(t); line != "ready" {
			t.Fatalf("holder: %q", line)
		}
		if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: 30, Busy: 5 * time.Second}); len(lines) != 1 || lines[0] != "done 30" {
			t.Fatalf("writer: %q", lines)
		}
		holder.Kill()
		for _, s := range []string{"", "-wal", "-shm"} {
			if st, err := os.Stat(e.db + s); err != nil || (s == "-wal" && st.Size() == 0) {
				t.Fatalf("x.db%s: %v", s, err)
			}
			if err := os.Chmod(e.db+s, 0o444); err != nil {
				t.Fatal(err)
			}
		}
		// The native answer, before the tripwire is installed.
		ndb, err := sql.Open("sqlite", sqliteuri.File(e.db, queryRO))
		if err != nil {
			t.Fatal(err)
		}
		ndb.SetMaxOpenConns(1)
		nativeCount, nativeCheck = countAndCheck(t, ndb)
		ndb.Close()
	})
	if nativeCount != rows || nativeCheck != "ok" {
		t.Fatalf("native read-only: count %d, integrity %q; want %d, ok", nativeCount, nativeCheck, rows)
	}
	_, db := e.openDB(t, e.db, true, 2)
	if n, ic := countAndCheck(t, db); n != nativeCount || ic != nativeCheck {
		t.Errorf("rooted read-only: count %d, integrity %q; native %d, %q", n, ic, nativeCount, nativeCheck)
	}
}

// TestShmRefused checks the -shm open, which happens at the first read of a
// WAL database: each file kind other than a regular file with one link is
// refused with SQLITE_PERM without blocking, a symlink with SQLITE_CANTOPEN
// whatever its target, as natively, and a directory that leaves the
// workspace directory with SQLITE_AUTH.
func TestShmRefused(t *testing.T) {
	query := func(t *testing.T, db *sql.DB) error {
		var err error
		withTimeout(t, kindGuard, "query", func() {
			var n int
			err = db.QueryRow("SELECT count(*) FROM t").Scan(&n)
		})
		return err
	}
	for _, k := range fileKinds {
		for _, ro := range []bool{false, true} {
			mode := "rw"
			if ro {
				mode = "ro"
			}
			t.Run(k.name+"/"+mode, func(t *testing.T) {
				e := newEnvIn(t, shortBase(t), func(t *testing.T, e *env) {
					walFixture(3)(t, e)
					k.plant(t, e.db+"-shm")
				})
				_, db := e.openDB(t, e.db, ro, 1)
				if err := query(t, db); sqliteCode(err) != lib.SQLITE_PERM {
					t.Errorf("query = %v, want SQLITE_PERM", err)
				}
			})
		}
	}

	t.Run("symlink", func(t *testing.T) {
		e := newEnv(t, walFixture(3))
		if err := os.WriteFile(filepath.Join(e.root, "in-shm"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{"in-shm", "missing-shm", filepath.Join(e.out, "exist.db"), filepath.Join(e.out, "missing-shm"), "../wsb/exist.db"} {
			if err := os.Symlink(target, e.db+"-shm"); err != nil {
				t.Fatal(err)
			}
			_, db := e.openDB(t, e.db, false, 1)
			if err := query(t, db); sqliteCode(err) != lib.SQLITE_CANTOPEN {
				t.Errorf("-shm -> %s: query = %v, want SQLITE_CANTOPEN", target, err)
			}
			db.Close()
			if err := os.Remove(e.db + "-shm"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(filepath.Join(e.root, "missing-shm")); err == nil {
			t.Error("a -shm symlink's target was created")
		}
	})

	// The database's directory is reached through an in-root link that is
	// moved to a second directory after the first connection, so the held
	// parent is not that directory and the -shm open walks the root. At the
	// walk, the directory has become a link out of the workspace directory.
	t.Run("outside", func(t *testing.T) {
		var a, b, link string
		e := newEnv(t, func(t *testing.T, e *env) {
			a, b, link = filepath.Join(e.root, "a"), filepath.Join(e.root, "b"), filepath.Join(e.root, "link")
			for _, d := range []string{a, b} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
				walDB(t, filepath.Join(d, "x.db"), 3)
			}
			if err := os.Symlink("a", link); err != nil {
				t.Fatal(err)
			}
		})
		g, db := e.openDB(t, filepath.Join(link, "x.db"), false, 2)
		ctx := context.Background()
		c1, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()
		var n int
		if err := c1.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if p := g.parent.Load(); p == nil || p.dir != "a" {
			t.Fatalf("held parent = %+v, want a", p)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("b", link); err != nil {
			t.Fatal(err)
		}
		var swapped atomic.Bool
		SetTestHook(func(op Op, name string) {
			if op == OpShmOpen && name == "b/x.db-shm" && swapped.CompareAndSwap(false, true) {
				if err := os.Rename(b, b+".moved"); err != nil {
					t.Error(err)
				}
				if err := os.Symlink(e.out, b); err != nil {
					t.Error(err)
				}
			}
		})
		t.Cleanup(func() { SetTestHook(nil) })
		c2, err := db.Conn(ctx)
		if err == nil {
			err = c2.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
			c2.Close()
		}
		if !swapped.Load() {
			t.Fatal("the -shm open of b/x.db never ran")
		}
		if sqliteCode(err) != lib.SQLITE_AUTH {
			t.Errorf("second connection = %v, want SQLITE_AUTH", err)
		}
		if _, err := os.Stat(filepath.Join(e.out, "x.db-shm")); err == nil {
			t.Error("a -shm file was created outside the workspace directory")
		}
	})
}

// TestShmLinkedAlias plants a second name for a live -shm file, as another
// database's -shm or -wal file. The open through that name is refused, and
// its descriptor stays open until the live node closes, so this process's
// locks on the live -shm file survive (closing any descriptor of a file
// drops the process's POSIX locks on it).
func TestShmLinkedAlias(t *testing.T) {
	for _, suffix := range []string{"-shm", "-wal"} {
		t.Run(suffix[1:], func(t *testing.T) {
			e := newEnv(t, func(t *testing.T, e *env) {
				walDB(t, e.db, 3)
				walDB(t, filepath.Join(e.root, "y.db"), 3)
			})
			ctx := context.Background()
			_, dbX := e.openDB(t, e.db, false, 1)
			c, err := dbX.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			holdLock(t, c, "shared")
			const live = "- - - R - - - - R"
			if got := probeShm(t, e.db); got != live {
				t.Fatalf("before: another process sees %q, want %q", got, live)
			}
			alias := filepath.Join(e.root, "y.db"+suffix)
			if err := os.Link(e.db+"-shm", alias); err != nil {
				t.Fatal(err)
			}
			_, dbY := e.openDB(t, filepath.Join(e.root, "y.db"), false, 1)
			var n int
			if err := dbY.QueryRow("SELECT count(*) FROM t").Scan(&n); sqliteCode(err) != lib.SQLITE_PERM {
				t.Errorf("y.db with %s linked to x.db-shm: %v, want SQLITE_PERM", suffix, err)
			}
			if got := probeShm(t, e.db); got != live {
				t.Errorf("after the refusal another process sees %q, want %q", got, live)
			}
			if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// shmChildEnv starts the test binary as a process that writes through this
// VFS and waits to be killed (see TestWALCrashRecovery).
const shmChildEnv = "QH_ROOTVFS_SHM_CHILD"

type shmChildScript struct {
	Root, Path string
	Rows       int
}

func init() {
	if raw, ok := os.LookupEnv(shmChildEnv); ok {
		os.Exit(shmChild(raw))
	}
}

// shmChild opens the database through a generation, begins a write that
// spills dirty pages into the WAL, reports "ready" and waits to be killed.
func shmChild(raw string) int {
	var s shmChildScript
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		fmt.Println("error", err)
		return 2
	}
	g, err := Open(Config{Root: s.Root, Path: s.Path})
	if err != nil {
		fmt.Println("error", err)
		return 2
	}
	cn, err := g.Connector(g.DSN(queryRW))
	if err != nil {
		fmt.Println("error", err)
		return 2
	}
	db := sql.OpenDB(cn)
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{"PRAGMA cache_size = 5", "BEGIN IMMEDIATE"} {
		if _, err := db.Exec(stmt); err != nil {
			fmt.Println("error", err)
			return 2
		}
	}
	for range s.Rows {
		if _, err := db.Exec("INSERT INTO t (v) VALUES (randomblob(4096))"); err != nil {
			fmt.Println("error", err)
			return 2
		}
	}
	fmt.Println("ready")
	bufio.NewReader(os.Stdin).ReadString('\n')
	return 0
}

// TestWALCrashRecovery kills a WAL writer mid-transaction, with dirty pages
// spilled into the WAL, on each side: the other side recovers the
// wal-index, sees only committed rows and keeps writing.
func TestWALCrashRecovery(t *testing.T) {
	shmLong(t)
	const initial = 100
	t.Run("native crash", func(t *testing.T) {
		e := newEnv(t, func(t *testing.T, e *env) {
			walDB(t, e.db, initial)
			h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActCrash, DB: e.db, Rows: 200})
			if line := h.Line(t); line != "ready" {
				t.Fatalf("helper: %q", line)
			}
			h.Kill()
			if st, err := os.Stat(e.db + "-wal"); err != nil || st.Size() == 0 {
				t.Fatalf("no WAL frames from the crashed writer: %v", err)
			}
		})
		_, db := e.openDB(t, e.db, false, 2)
		if n, ic := countAndCheck(t, db); n != initial || ic != "ok" {
			t.Errorf("after the crash: count %d, integrity %q; want %d, ok", n, ic, initial)
		}
		for range 10 {
			if _, err := db.Exec("INSERT INTO t (v) VALUES ('after')"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		if n, ic := countAndCheck(t, db); n != initial+10 || ic != "ok" {
			t.Errorf("after the writes: count %d, integrity %q; want %d, ok", n, ic, initial+10)
		}
	})
	t.Run("rooted crash", func(t *testing.T) {
		e := newEnv(t, walFixture(initial))
		raw, err := json.Marshal(shmChildScript{Root: e.root, Path: e.db, Rows: 200})
		if err != nil {
			t.Fatal(err)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^$")
		cmd.Env = append(os.Environ(), shmChildEnv+"="+string(raw), "GORACE=atexit_sleep_ms=0")
		cmd.Stderr = os.Stderr
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		defer stdin.Close()
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		cmd.Process.Kill()
		cmd.Wait()
		if strings.TrimSpace(line) != "ready" {
			t.Fatalf("child: %q", line)
		}
		if st, err := os.Stat(e.db + "-wal"); err != nil || st.Size() == 0 {
			t.Fatalf("no WAL frames from the crashed writer: %v", err)
		}

		// A native process recovers, checkpoints and writes.
		if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActCheckpoint, DB: e.db, Mode: "TRUNCATE", Busy: 5 * time.Second}); len(lines) != 1 || lines[0] != "checkpoint 0 0 0" {
			t.Errorf("native checkpoint after the crash: %q, want checkpoint 0 0 0", lines)
		}
		if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: 10, Busy: 5 * time.Second}); len(lines) != 1 || lines[0] != "done 10" {
			t.Errorf("native write after the crash: %q", lines)
		}
		_, db := e.openDB(t, e.db, true, 1)
		if n, ic := countAndCheck(t, db); n != initial+10 || ic != "ok" {
			t.Errorf("count %d, integrity %q; want %d, ok", n, ic, initial+10)
		}
	})
}
