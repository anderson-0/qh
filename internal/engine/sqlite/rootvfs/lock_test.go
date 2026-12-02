//go:build linux || darwin || windows

package rootvfs

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
	"github.com/anderson-0/qh/internal/sqliteuri"
)

// probeMain returns what another process sees on the database file's
// PENDING, RESERVED and SHARED ranges: "-" for no lock, "R" for a read lock
// and "W" for a write lock.
func probeMain(t *testing.T, path string) string {
	t.Helper()
	lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActProbe, DB: path, Ranges: rootvfstest.MainLockRanges})
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "locks ") {
		t.Fatalf("probe: %q", lines)
	}
	return strings.TrimPrefix(lines[0], "locks ")
}

// dbScheme returns the lock scheme of g's open database files, which must
// all use the same one.
func dbScheme(t *testing.T, g *Gen) lockScheme {
	t.Helper()
	handleMu.RLock()
	defer handleMu.RUnlock()
	var s lockScheme
	for _, f := range files {
		if f.g != g || !f.db {
			continue
		}
		if s != 0 && f.scheme != s {
			t.Fatalf("database files use schemes %d and %d", s, f.scheme)
		}
		s = f.scheme
	}
	if s == 0 {
		t.Fatal("no open database file")
	}
	return s
}

// holdLock begins a transaction on c that holds the named lock: "shared",
// "reserved" or "exclusive".
func holdLock(t *testing.T, c *sql.Conn, lock string) {
	t.Helper()
	ctx := context.Background()
	var err error
	switch lock {
	case "shared":
		if _, err = c.ExecContext(ctx, "BEGIN"); err == nil {
			var n int
			err = c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n)
		}
	case "reserved":
		_, err = c.ExecContext(ctx, "BEGIN IMMEDIATE")
	case "exclusive":
		_, err = c.ExecContext(ctx, "BEGIN EXCLUSIVE")
	}
	if err != nil {
		t.Fatalf("hold %s: %v", lock, err)
	}
}

// TestLockBytes compares the lock bytes another process sees while this
// VFS holds each lock with what it sees while the native VFS does.
func TestLockBytes(t *testing.T) {
	e := newEnv(t, fixture(3))
	nat := filepath.Join(t.TempDir(), "n.db")
	nativeExec(t, nat, "PRAGMA journal_mode=DELETE", "CREATE TABLE t (a)", "INSERT INTO t VALUES (1)")
	ndb, err := sql.Open("sqlite", sqliteuri.File(nat, queryRW))
	if err != nil {
		t.Fatal(err)
	}
	defer ndb.Close()
	_, rdb := e.openDB(t, e.db, false, 1)

	want := map[string]string{
		"shared":    "- - R",
		"reserved":  "- W R",
		"exclusive": "W W W",
	}
	ctx := context.Background()
	for _, lock := range []string{"shared", "reserved", "exclusive"} {
		for _, side := range []struct {
			name string
			db   *sql.DB
			path string
		}{{"native", ndb, nat}, {"rooted", rdb, e.db}} {
			c, err := side.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			holdLock(t, c, lock)
			if got := probeMain(t, side.path); got != want[lock] {
				t.Errorf("%s %s: another process sees %q, want %q", side.name, lock, got, want[lock])
			}
			if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
			c.Close()
		}
	}
	if got := probeMain(t, e.db); got != "- - -" {
		t.Errorf("after the transactions another process sees %q, want no locks", got)
	}

	// Exclusion in both directions: a native writer in another process
	// keeps this VFS from writing, and the reverse.
	c, err := rdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "immediate"})
	if line := h.Line(t); line != "ready" {
		t.Fatalf("helper: %q", line)
	}
	if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); sqliteCode(err) != 5 {
		t.Errorf("BEGIN IMMEDIATE beside a native writer = %v, want SQLITE_BUSY", err)
	}
	h.Wait(t)
	holdLock(t, c, "exclusive")
	if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "immediate"}); len(lines) != 1 || lines[0] != "rc 5" {
		t.Errorf("native BEGIN IMMEDIATE beside this VFS's EXCLUSIVE: %q, want rc 5", lines)
	}
	if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

// TestLocksSurviveCloses checks that closing connections, and a whole
// generation, never releases a lock that another connection of this process
// holds on the same file. Under POSIX locks their descriptors stay open
// until it is released; OFD locks need no deferred close.
func TestLocksSurviveCloses(t *testing.T) {
	e := newEnv(t, fixture(3))
	ctx := context.Background()
	gA, dbA := e.openDB(t, e.db, false, 4)
	dbA.SetMaxIdleConns(0) // a released connection closes at once

	holder, err := dbA.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	holdLock(t, holder, "shared")

	read := func(c *sql.Conn) {
		t.Helper()
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 3 {
			t.Fatalf("count = %d, %v", n, err)
		}
	}
	var others []*sql.Conn
	for range 3 {
		c, err := dbA.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		read(c)
		others = append(others, c)
	}
	for _, c := range others {
		c.Close()
	}

	gB, dbB := e.openDB(t, e.db, true, 4)
	others = others[:0]
	for range 3 {
		c, err := dbB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		read(c)
		others = append(others, c)
	}
	for _, c := range others {
		c.Close()
	}
	dbB.Close()
	gB.Close()
	waitClosed(t, gB.Closed())

	wantDeferred := 6
	if dbScheme(t, gA) == schemeOFD {
		wantDeferred = 0
	}
	if n := pendingCount(); n != wantDeferred {
		t.Errorf("%d closes deferred, want %d", n, wantDeferred)
	}
	if got := probeMain(t, e.db); got != "- - R" {
		t.Errorf("after the closes another process sees %q, want the shared lock", got)
	}
	if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "exclusive"}); len(lines) != 1 || lines[0] != "rc 5" {
		t.Errorf("native BEGIN EXCLUSIVE: %q, want rc 5", lines)
	}

	if _, err := holder.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if n := pendingCount(); n != 0 {
		t.Errorf("%d closes still deferred after the lock was released", n)
	}
	if got := probeMain(t, e.db); got != "- - -" {
		t.Errorf("after the release another process sees %q, want no locks", got)
	}
}

// TestLockSharedBlocksWriter holds SHARED on one connection while another
// connection of this process commits with no busy timeout: the commit gets
// SQLITE_BUSY, because the other connection's read would be lost. POSIX
// locks do not conflict within one process, so under them only the
// in-process count keeps the writer out; OFD locks of two descriptors
// conflict. Both connections belong to one generation, or to two.
func TestLockSharedBlocksWriter(t *testing.T) {
	for _, two := range []bool{false, true} {
		name := "one generation"
		if two {
			name = "two generations"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, fixture(3))
			ctx := context.Background()
			_, dbA := e.openDB(t, e.db, false, 2)
			dbB := dbA
			if two {
				_, dbB = e.openDB(t, e.db, false, 1)
			}
			reader, err := dbA.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			writer, err := dbB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			if _, err := writer.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
				t.Fatal(err)
			}

			holdLock(t, reader, "shared")
			if _, err := writer.ExecContext(ctx, "INSERT INTO t (v) VALUES ('w')"); sqliteCode(err) != 5 {
				t.Errorf("commit beside a reader = %v, want SQLITE_BUSY", err)
			}
			var n int
			if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 3 {
				t.Errorf("reader sees %d rows, %v; want 3", n, err)
			}
			if _, err := reader.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.ExecContext(ctx, "INSERT INTO t (v) VALUES ('w')"); err != nil {
				t.Errorf("commit after the reader finished = %v", err)
			}
		})
	}
}

// TestLockPending brings connection A to PENDING: A holds RESERVED, and its
// commit gets SQLITE_BUSY while another connection holds SHARED. Another
// process then sees the pending and reserved bytes write-locked beside the
// shared lock, and no new reader gets SHARED: neither another connection of
// this process nor a native process.
func TestLockPending(t *testing.T) {
	e := newEnv(t, fixture(3))
	ctx := context.Background()
	_, db := e.openDB(t, e.db, false, 3)
	conn := func() *sql.Conn {
		t.Helper()
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b, c := conn(), conn(), conn()

	holdLock(t, b, "shared")
	holdLock(t, a, "reserved")
	if _, err := a.ExecContext(ctx, "INSERT INTO t (v) VALUES ('a')"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ExecContext(ctx, "COMMIT"); sqliteCode(err) != 5 {
		t.Fatalf("commit beside a reader = %v, want SQLITE_BUSY", err)
	}
	if got := probeMain(t, e.db); got != "W W R" {
		t.Errorf("at PENDING another process sees %q, want \"W W R\"", got)
	}
	var n int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); sqliteCode(err) != 5 {
		t.Errorf("new reader beside PENDING = %d, %v; want SQLITE_BUSY", n, err)
	}
	if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "shared"}); len(lines) != 1 || lines[0] != "rc 5" {
		t.Errorf("native shared hold beside PENDING: %q, want rc 5", lines)
	}

	if _, err := b.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatalf("commit after the reader finished = %v", err)
	}
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 4 {
		t.Errorf("count = %d, %v; want 4", n, err)
	}
	if got := probeMain(t, e.db); got != "- - -" {
		t.Errorf("after the commits another process sees %q, want no locks", got)
	}
}

// TestLockDowngrade commits on a connection while a query on that same
// connection is still open, so the lock drops from EXCLUSIVE to SHARED
// instead of to none. Another process then sees only the shared lock: the
// pending and reserved bytes are both released.
func TestLockDowngrade(t *testing.T) {
	e := newEnv(t, fixture(3))
	ctx := context.Background()
	_, db := e.openDB(t, e.db, false, 1)
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	rows, err := c.QueryContext(ctx, "SELECT v FROM t")
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatalf("no rows: %v", rows.Err())
	}
	if _, err := c.ExecContext(ctx, "INSERT INTO t (v) VALUES ('d')"); err != nil {
		t.Fatal(err)
	}
	if got := probeMain(t, e.db); got != "- - R" {
		t.Errorf("after a commit beside an open query another process sees %q, want \"- - R\"", got)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if got := probeMain(t, e.db); got != "- - -" {
		t.Errorf("after the query closed another process sees %q, want no locks", got)
	}
}
