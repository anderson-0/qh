//go:build linux || darwin

package rootvfs

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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

// peerEnv starts the test binary as a peer process that runs statements on
// one connection (see startPeer).
const peerEnv = "QH_ROOTVFS_PEER"

// peerScript is what a peer process runs: Before, then it reports "ready"
// and waits for a line on its input, then After, and it reports "done". A
// failure reports "rc <code>" for an SQLite error, or "error <text>".
type peerScript struct {
	Root   string // workspace directory to open Path through; "" opens it with SQLite's default VFS
	Path   string
	POSIX  bool // use the POSIX lock scheme
	Before []string
	After  []string
}

func init() {
	if raw, ok := os.LookupEnv(peerEnv); ok {
		os.Exit(runPeer(raw))
	}
}

func runPeer(raw string) int {
	var s peerScript
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		fmt.Println("error", err)
		return 2
	}
	fail := func(err error) int {
		if c := sqliteCode(err); c >= 0 {
			fmt.Println("rc", c)
		} else {
			fmt.Println("error", strings.ReplaceAll(err.Error(), "\n", " "))
		}
		return 0
	}
	var db *sql.DB
	if s.Root == "" {
		var err error
		if db, err = sql.Open("sqlite", sqliteuri.File(s.Path, queryRW)); err != nil {
			return fail(err)
		}
	} else {
		SetLockSchemeForTest(s.POSIX)
		g, err := Open(Config{Root: s.Root, Path: s.Path})
		if err != nil {
			return fail(err)
		}
		cn, err := g.Connector(g.DSN(queryRW))
		if err != nil {
			return fail(err)
		}
		db = sql.OpenDB(cn)
	}
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return fail(err)
	}
	for _, stmt := range s.Before {
		if _, err := c.ExecContext(ctx, stmt); err != nil {
			return fail(err)
		}
	}
	fmt.Println("ready")
	bufio.NewReader(os.Stdin).ReadString('\n')
	for _, stmt := range s.After {
		if _, err := c.ExecContext(ctx, stmt); err != nil {
			return fail(err)
		}
	}
	fmt.Println("done")
	return 0
}

// peer is a running peer process.
type peer struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string
	done  chan struct{}
}

// startPeer starts a peer process with s and waits for it to report
// "ready". The process is killed at the end of the test if it still runs.
func startPeer(t *testing.T, s peerScript) *peer {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &peer{lines: make(chan string, 16), done: make(chan struct{})}
	p.cmd = exec.Command(exe, "-test.run=^$")
	p.cmd.Env = append(os.Environ(), peerEnv+"="+string(raw), "GORACE=atexit_sleep_ms=0")
	p.cmd.Stderr = os.Stderr
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
		close(p.lines)
		p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(p.kill)
	if line := p.line(t); line != "ready" {
		t.Fatalf("peer: %q", line)
	}
	return p
}

// line returns the peer's next line, failing the test after 30 s.
func (p *peer) line(t *testing.T) string {
	t.Helper()
	select {
	case l, ok := <-p.lines:
		if !ok {
			t.Fatal("peer exited without a line")
		}
		return l
	case <-time.After(30 * time.Second):
		p.kill()
		t.Fatal("no line from the peer within 30 s")
		return ""
	}
}

// finish lets the peer run After and returns its last line.
func (p *peer) finish(t *testing.T) string {
	t.Helper()
	if _, err := io.WriteString(p.stdin, "\n"); err != nil {
		t.Fatal(err)
	}
	return p.line(t)
}

// kill kills the peer at once and waits for it to exit.
func (p *peer) kill() {
	p.cmd.Process.Kill()
	for range p.lines {
	}
	<-p.done
}

// lockSchemes lists the lock schemes to run under: OFD locks and the POSIX
// fallback on Linux, the POSIX scheme elsewhere.
func lockSchemes() []bool {
	if runtime.GOOS == "linux" {
		return []bool{false, true}
	}
	return []bool{true}
}

// withLockScheme makes files opened in the rest of the test use the POSIX
// scheme when posix is true, and OFD locks otherwise.
func withLockScheme(t *testing.T, posix bool) {
	t.Helper()
	prev := forcePOSIX.Load()
	SetLockSchemeForTest(posix)
	t.Cleanup(func() { SetLockSchemeForTest(prev) })
}

// lockSchemeName names the scheme withLockScheme selects.
func lockSchemeName(posix bool) string {
	if posix {
		return "posix"
	}
	return "ofd"
}

// pinnedConn returns a connection of db with no busy timeout, closed at the
// end of the test.
func pinnedConn(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := c.ExecContext(context.Background(), "PRAGMA busy_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestJournalBesideReservedHolder writes a transaction that holds RESERVED
// with synchronous=OFF, so its live journal already starts with a synced
// header, as a hot journal does. A reader then opens the database through a
// generation, with no busy timeout. The reserved lock tells it the journal
// is live: it reads the committed rows, never plays the journal back and
// leaves it untouched, and the writer commits afterwards. The writer is a
// native process, a process using this VFS, another generation or another
// connection of the reader's generation. A native reader beside a holder
// using this VFS sees the same. It runs under each lock scheme.
func TestJournalBesideReservedHolder(t *testing.T) {
	const rows = 100
	write := []string{"PRAGMA synchronous = OFF", "BEGIN IMMEDIATE", "INSERT INTO t (v) SELECT v FROM t"}
	for _, posix := range lockSchemes() {
		t.Run(lockSchemeName(posix), func(t *testing.T) {
			for _, holder := range []string{"native process", "rooted process", "other generation", "same generation"} {
				t.Run(holder, func(t *testing.T) {
					withLockScheme(t, posix)
					e := newEnv(t, fixture(rows))
					ctx := context.Background()
					_, rdb := e.openDB(t, e.db, false, 2)
					reader := pinnedConn(t, rdb)

					var commit func() error
					switch holder {
					case "native process", "rooted process":
						s := peerScript{Path: e.db, POSIX: posix, Before: write, After: []string{"COMMIT"}}
						if holder == "rooted process" {
							s.Root = e.root
						}
						p := startPeer(t, s)
						commit = func() error {
							if line := p.finish(t); line != "done" {
								return fmt.Errorf("peer commit: %s", line)
							}
							return nil
						}
					default:
						db := rdb
						if holder == "other generation" {
							_, db = e.openDB(t, e.db, false, 1)
						}
						c := pinnedConn(t, db)
						for _, stmt := range write {
							if _, err := c.ExecContext(ctx, stmt); err != nil {
								t.Fatalf("%s: %v", stmt, err)
							}
						}
						commit = func() error {
							_, err := c.ExecContext(ctx, "COMMIT")
							return err
						}
					}

					jpath := e.db + "-journal"
					if !hotHeader(jpath) {
						t.Fatal("the live journal does not start with a synced header; the case would not test hot-journal detection")
					}
					before, err := os.ReadFile(jpath)
					if err != nil {
						t.Fatal(err)
					}

					var n int
					if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != rows {
						t.Errorf("read beside the live journal: %d rows, %v; want %d", n, err, rows)
					}
					if !strings.HasSuffix(holder, "process") {
						h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "shared"})
						if line := h.Line(t); line != "ready" {
							t.Errorf("native read beside the live journal: %q, want ready", line)
						}
						h.Wait(t)
					}
					after, err := os.ReadFile(jpath)
					if err != nil || !bytes.Equal(after, before) {
						t.Errorf("the live journal changed or went away during the reads: %v", err)
					}

					if err := commit(); err != nil {
						t.Fatal(err)
					}
					if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 2*rows {
						t.Errorf("after the commit: %d rows, %v; want %d", n, err, 2*rows)
					}
					var ic string
					if err := reader.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ic); err != nil || ic != "ok" {
						t.Errorf("integrity_check = %q, %v", ic, err)
					}
				})
			}
		})
	}
}

// linkDB makes root/link.db a relative symlink to x.db, the database the
// rooted side opens in the "link" cases.
func linkDB(t *testing.T, e *env) string {
	t.Helper()
	p := filepath.Join(e.root, "link.db")
	if err := os.Symlink("x.db", p); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestInteropLockExclusion holds each lock on one side, a native process or
// a generation, and tries a read and a write with no busy timeout on the
// other. A read succeeds beside SHARED and RESERVED and fails beside
// EXCLUSIVE; a write fails beside each. Once the holder ends its
// transaction, the other side writes. The generation opens the database by
// its name or through an in-root symlink.
func TestInteropLockExclusion(t *testing.T) {
	native := map[string]string{"shared": "shared", "reserved": "immediate", "exclusive": "exclusive"}
	for _, via := range []string{"name", "link"} {
		for _, lock := range []string{"shared", "reserved", "exclusive"} {
			readOK := lock != "exclusive"
			t.Run(via+"/native holds "+lock, func(t *testing.T) {
				e := newEnv(t, fixture(3))
				path := e.db
				if via == "link" {
					path = linkDB(t, e)
				}
				_, db := e.openDB(t, path, false, 2)
				c := pinnedConn(t, db)
				ctx := context.Background()

				h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: native[lock]})
				if line := h.Line(t); line != "ready" {
					t.Fatalf("native hold: %q", line)
				}
				var n int
				err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
				if readOK && (err != nil || n != 3) {
					t.Errorf("read beside native %s: %d rows, %v", lock, n, err)
				}
				if !readOK && sqliteCode(err) != 5 {
					t.Errorf("read beside native %s: %v, want SQLITE_BUSY", lock, err)
				}
				if _, err := c.ExecContext(ctx, "INSERT INTO t (v) VALUES ('rooted')"); sqliteCode(err) != 5 {
					t.Errorf("write beside native %s: %v, want SQLITE_BUSY", lock, err)
				}
				if rest := h.Wait(t); len(rest) != 1 || rest[0] != "done" {
					t.Fatalf("native release: %q", rest)
				}
				if _, err := c.ExecContext(ctx, "INSERT INTO t (v) VALUES ('rooted')"); err != nil {
					t.Errorf("write after the native release: %v", err)
				}
				if n, ic := countAndCheck(t, db); n != 4 || ic != "ok" {
					t.Errorf("count %d, integrity %q; want 4, ok", n, ic)
				}
			})
			t.Run(via+"/rooted holds "+lock, func(t *testing.T) {
				e := newEnv(t, fixture(3))
				path := e.db
				if via == "link" {
					path = linkDB(t, e)
				}
				_, db := e.openDB(t, path, false, 2)
				c := pinnedConn(t, db)
				holdLock(t, c, lock)

				h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "shared"})
				line := h.Line(t)
				switch {
				case readOK && line == "ready":
					h.Wait(t)
				case readOK:
					t.Errorf("native read beside rooted %s: %q, want ready", lock, line)
				case line != "rc 5":
					t.Errorf("native read beside rooted %s: %q, want rc 5", lock, line)
				}
				if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: 1}); len(lines) != 1 || lines[0] != "rc 5" {
					t.Errorf("native write beside rooted %s: %q, want rc 5", lock, lines)
				}
				if _, err := c.ExecContext(context.Background(), "ROLLBACK"); err != nil {
					t.Fatal(err)
				}
				if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: 1}); len(lines) != 1 || lines[0] != "done 1" {
					t.Errorf("native write after the rooted release: %q", lines)
				}
				if n, ic := countAndCheck(t, db); n != 4 || ic != "ok" {
					t.Errorf("count %d, integrity %q; want 4, ok", n, ic)
				}
			})
		}
	}
}

// TestInteropWAL runs a native writer process beside writers and readers
// that open a WAL database through an in-root symlink, with checkpoints from
// both sides and a native reader holding a snapshot while the rooted side
// writes and checkpoints. Reads never go backwards, every commit lands and
// the database checks out.
func TestInteropWAL(t *testing.T) {
	const initial, commits = 20, 50
	e := newEnv(t, walFixture(initial))
	link := linkDB(t, e)
	_, rw := e.openDB(t, link, false, 2)
	_, ro := e.openDB(t, link, true, 2)
	ctx := context.Background()

	h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: commits, Busy: 5 * time.Second, Retry: true})
	var (
		wg   sync.WaitGroup
		stop atomic.Bool
		errs = make(chan error, 8)
	)
	wg.Go(func() {
		for range commits {
			if err := retryBusy(func() error {
				_, err := rw.ExecContext(ctx, "INSERT INTO t (v) VALUES ('rooted')")
				return err
			}); err != nil {
				errs <- fmt.Errorf("rooted write: %w", err)
				return
			}
		}
	})
	wg.Go(func() {
		last := 0
		for !stop.Load() {
			var n int
			if err := retryBusy(func() error { return ro.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n) }); err != nil {
				errs <- fmt.Errorf("rooted read: %w", err)
				return
			}
			if n < last {
				errs <- fmt.Errorf("rooted read went back from %d to %d", last, n)
				return
			}
			last = n
		}
	})
	if lines := h.Wait(t); len(lines) != 1 || lines[0] != "done "+strconv.Itoa(commits) {
		t.Errorf("native writer: %q", lines)
	}
	if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActCheckpoint, DB: e.db, Mode: "PASSIVE", Busy: 5 * time.Second}); len(lines) != 1 || !strings.HasPrefix(lines[0], "checkpoint 0 ") {
		t.Errorf("native checkpoint: %q", lines)
	}
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// A native reader holds its snapshot while the rooted side writes and
	// checkpoints; the checkpoint cannot pass the reader's snapshot.
	reader := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "shared", Busy: 5 * time.Second})
	if line := reader.Line(t); line != "ready" {
		t.Fatalf("native reader: %q", line)
	}
	if _, err := rw.ExecContext(ctx, "INSERT INTO t (v) VALUES ('beside a reader')"); err != nil {
		t.Errorf("rooted write beside a native reader: %v", err)
	}
	var busy, log, ckpt int
	if err := rw.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &ckpt); err != nil || ckpt >= log {
		t.Errorf("rooted checkpoint beside a native reader: busy %d, log %d, checkpointed %d, %v; want it held back", busy, log, ckpt, err)
	}
	reader.Wait(t)
	if err := rw.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &ckpt); err != nil || busy != 0 {
		t.Errorf("rooted checkpoint: busy %d, %v", busy, err)
	}
	if n, ic := countAndCheck(t, ro); n != initial+2*commits+1 || ic != "ok" {
		t.Errorf("count %d, integrity %q; want %d, ok", n, ic, initial+2*commits+1)
	}
}

// TestInteropRollbackCrash kills a rollback-mode writer mid-transaction, with
// dirty pages spilled into the database, on each side. The other side plays
// the hot journal back, sees only committed rows and keeps writing. The
// generation opens the database by its name or through an in-root symlink.
func TestInteropRollbackCrash(t *testing.T) {
	shmLong(t)
	const initial = 100
	spill := []string{"PRAGMA cache_size = 5", "BEGIN IMMEDIATE",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 200) INSERT INTO t (v) SELECT randomblob(4096) FROM c"}
	for _, via := range []string{"name", "link"} {
		t.Run(via+"/native crash", func(t *testing.T) {
			e := newEnv(t, func(t *testing.T, e *env) {
				fixture(initial)(t, e)
				h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActCrash, DB: e.db, Rows: 200})
				if line := h.Line(t); line != "ready" {
					t.Fatalf("helper: %q", line)
				}
				h.Kill()
				if !hotHeader(e.db + "-journal") {
					t.Fatal("the crashed writer left no hot journal")
				}
			})
			path := e.db
			if via == "link" {
				path = linkDB(t, e)
			}
			_, db := e.openDB(t, path, false, 2)
			if n, ic := countAndCheck(t, db); n != initial || ic != "ok" {
				t.Errorf("after the crash: count %d, integrity %q; want %d, ok", n, ic, initial)
			}
			for range 10 {
				if _, err := db.Exec("INSERT INTO t (v) VALUES ('after')"); err != nil {
					t.Fatal(err)
				}
			}
			if n, ic := countAndCheck(t, db); n != initial+10 || ic != "ok" {
				t.Errorf("after the writes: count %d, integrity %q; want %d, ok", n, ic, initial+10)
			}
			if _, err := os.Lstat(e.db + "-journal"); err == nil {
				t.Error("the journal is still there")
			}
		})
		t.Run(via+"/rooted crash", func(t *testing.T) {
			e := newEnv(t, fixture(initial))
			path := e.db
			if via == "link" {
				path = linkDB(t, e)
			}
			p := startPeer(t, peerScript{Root: e.root, Path: path, POSIX: forcePOSIX.Load(), Before: spill})
			p.kill()
			if !hotHeader(e.db + "-journal") {
				t.Fatal("the crashed writer left no hot journal")
			}
			if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: 10, Busy: 5 * time.Second}); len(lines) != 1 || lines[0] != "done 10" {
				t.Errorf("native write after the crash: %q", lines)
			}
			_, db := e.openDB(t, path, true, 1)
			if n, ic := countAndCheck(t, db); n != initial+10 || ic != "ok" {
				t.Errorf("count %d, integrity %q; want %d, ok", n, ic, initial+10)
			}
		})
	}
}

// TestInteropCLI repeats lock exclusion with the system's sqlite3 command,
// where one is installed, and records its version.
func TestInteropCLI(t *testing.T) {
	shmLong(t)
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("no sqlite3 command on this system")
	}
	out, err := exec.Command(cli, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s %s", cli, strings.TrimSpace(string(out)))
	ctx := context.Background()

	t.Run("cli holds exclusive", func(t *testing.T) {
		e := newEnv(t, fixture(3))
		_, db := e.openDB(t, e.db, false, 2)
		c := pinnedConn(t, db)
		cmd := exec.Command(cli, e.db)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill()
			cmd.Wait()
		})
		if _, err := io.WriteString(stdin, "BEGIN EXCLUSIVE;\n"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for probeMain(t, e.db) != "W W W" {
			if time.Now().After(deadline) {
				t.Fatal("sqlite3 did not take EXCLUSIVE within 15 s")
			}
			time.Sleep(20 * time.Millisecond)
		}
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); sqliteCode(err) != 5 {
			t.Errorf("read beside sqlite3's EXCLUSIVE: %v, want SQLITE_BUSY", err)
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO t (v) VALUES ('rooted')"); sqliteCode(err) != 5 {
			t.Errorf("write beside sqlite3's EXCLUSIVE: %v, want SQLITE_BUSY", err)
		}
		io.WriteString(stdin, "ROLLBACK;\n.quit\n")
		stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("sqlite3: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("sqlite3 did not exit within 15 s")
		}
		if _, err := c.ExecContext(ctx, "INSERT INTO t (v) VALUES ('rooted')"); err != nil {
			t.Errorf("write after sqlite3 quit: %v", err)
		}
	})

	for _, lock := range []string{"shared", "reserved", "exclusive"} {
		t.Run("rooted holds "+lock, func(t *testing.T) {
			e := newEnv(t, fixture(3))
			_, db := e.openDB(t, e.db, false, 2)
			c := pinnedConn(t, db)
			holdLock(t, c, lock)
			run := func(sql string) (string, error) {
				cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				out, err := exec.CommandContext(cctx, cli, e.db, sql).CombinedOutput()
				return strings.TrimSpace(string(out)), err
			}
			out, err := run("SELECT count(*) FROM t;")
			if lock != "exclusive" && (err != nil || out != "3") {
				t.Errorf("sqlite3 read beside rooted %s: %q, %v; want 3", lock, out, err)
			}
			if lock == "exclusive" && (err == nil || !strings.Contains(out, "locked")) {
				t.Errorf("sqlite3 read beside rooted %s: %q, %v; want database is locked", lock, out, err)
			}
			if out, err := run("INSERT INTO t (v) VALUES ('cli');"); err == nil || !strings.Contains(out, "locked") {
				t.Errorf("sqlite3 write beside rooted %s: %q, %v; want database is locked", lock, out, err)
			}
			if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			if out, err := run("INSERT INTO t (v) VALUES ('cli');"); err != nil {
				t.Errorf("sqlite3 write after the rooted release: %q, %v", out, err)
			}
			if n, ic := countAndCheck(t, db); n != 4 || ic != "ok" {
				t.Errorf("count %d, integrity %q; want 4, ok", n, ic)
			}
		})
	}
}

// TestInteropConcurrentSidecarCreate creates the same -wal and -shm files
// from several opens at the same moment. Each open gets the file read-write:
// none falls back to read-only because another open won the race to create
// it. First through the VFS directly, then with connections of several
// generations, read-write and read-only, beside a native writer process, on
// a WAL database whose -wal and -shm files do not exist yet.
func TestInteropConcurrentSidecarCreate(t *testing.T) {
	t.Run("opens", func(t *testing.T) {
		e := newEnv(t, fixture(1))
		g, _ := e.openDB(t, e.db, false, 1)
		main, rc := callFullPathname(g, e.db, 1024)
		if rc != lib.SQLITE_OK && rc != lib.SQLITE_OK_SYMLINK {
			t.Fatalf("xFullPathname: %d", rc)
		}
		const openers = 4
		flags := int32(lib.SQLITE_OPEN_WAL | lib.SQLITE_OPEN_READWRITE | lib.SQLITE_OPEN_CREATE)
		for range 200 {
			var wg sync.WaitGroup
			start := make(chan struct{})
			out := make([]int32, openers)
			rcs := make([]int32, openers)
			for i := range openers {
				wg.Go(func() {
					<-start
					rcs[i], out[i] = callOpen(g, main+"-wal", flags)
				})
			}
			close(start)
			wg.Wait()
			for i := range openers {
				if rcs[i] != 0 || out[i]&lib.SQLITE_OPEN_READWRITE == 0 {
					t.Fatalf("open %d of a new -wal: rc %d, flags %#x; want it read-write", i, rcs[i], out[i])
				}
			}
			if err := os.Remove(e.db + "-wal"); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("connections", func(t *testing.T) {
		const rounds, writers = 20, 3
		for r := range rounds {
			ok := t.Run(strconv.Itoa(r), func(t *testing.T) {
				e := newEnv(t, walFixture(3))
				if _, err := os.Lstat(e.db + "-wal"); err == nil {
					t.Fatal("the fixture left a -wal file")
				}
				var rws []*sql.DB
				for range writers {
					_, db := e.openDB(t, e.db, false, 1)
					rws = append(rws, db)
				}
				_, ro := e.openDB(t, e.db, true, 1)
				// Open every connection first, so that the reads after the start
				// open the -wal and -shm files as close together as they can.
				for _, db := range append(slices.Clone(rws), ro) {
					if err := db.Ping(); err != nil {
						t.Fatal(err)
					}
				}
				h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: 5, Busy: 5 * time.Second, Retry: true})

				var wg sync.WaitGroup
				start := make(chan struct{})
				errs := make(chan error, writers+1)
				for _, db := range rws {
					wg.Go(func() {
						<-start
						if err := retryBusy(func() error {
							_, err := db.Exec("INSERT INTO t (v) VALUES ('rooted')")
							return err
						}); err != nil {
							errs <- fmt.Errorf("rooted write: %w", err)
						}
					})
				}
				wg.Go(func() {
					<-start
					var n int
					if err := retryBusy(func() error { return ro.QueryRow("SELECT count(*) FROM t").Scan(&n) }); err != nil {
						errs <- fmt.Errorf("rooted read: %w", err)
					}
				})
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					t.Error(err)
				}
				if lines := h.Wait(t); len(lines) != 1 || lines[0] != "done 5" {
					t.Errorf("native writer: %q", lines)
				}
				if n, ic := countAndCheck(t, rws[0]); n != 3+writers+5 || ic != "ok" {
					t.Errorf("count %d, integrity %q; want %d, ok", n, ic, 3+writers+5)
				}
			})
			if !ok {
				break
			}
		}
	})
}
