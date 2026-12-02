//go:build linux || darwin || windows

package rootvfs

import (
	"database/sql"
	"os"
	"strconv"
	"testing"
)

// traceMark makes a system call that names mark, so that a system call
// trace of the test can be split into its parts: on Linux, strace shows a
// failed newfstatat (or stat) of "/qh-rootvfs-trace-<mark>". The path never
// exists and lies outside every directory the test uses.
func traceMark(mark string) {
	os.Lstat("/qh-rootvfs-trace-" + mark)
}

// TestTraceWorkload runs a workload that reaches every kind of file a
// generation opens, for a system call trace (strace on Linux, Process
// Monitor on Windows): rollback-mode writes, a temporary table and index, a
// switch to WAL, WAL writes, a TRUNCATE checkpoint, a close and a read-only
// reopen. Every file in the workspace directory, the database included, is
// created and opened through the generation. It logs the workspace
// directory and marks the start and end of the workload (see traceMark). It
// runs only with QH_ROOTVFS_TRACE=1.
func TestTraceWorkload(t *testing.T) {
	if os.Getenv("QH_ROOTVFS_TRACE") != "1" {
		t.Skip("trace workload; set QH_ROOTVFS_TRACE=1")
	}
	e := newEnv(t, nil)
	t.Logf("workspace directory: %s", e.root)
	open := func(readOnly bool, q string) (*Gen, *sql.DB) {
		t.Helper()
		g, err := Open(Config{Root: e.root, Path: e.db, ReadOnly: readOnly})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		cn, err := g.Connector(g.DSN(q))
		if err != nil {
			t.Fatal(err)
		}
		db := sql.OpenDB(cn)
		db.SetMaxOpenConns(1)
		return g, db
	}
	exec := func(db *sql.DB, stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	closeGen := func(g *Gen, db *sql.DB) {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		g.Close()
		waitClosed(t, g.Closed())
	}

	o := traceOpens(t)
	h := traceHook(t)
	traceMark("begin")
	g, db := open(false, "mode=rwc&_busy_timeout=5000")
	exec(db, "PRAGMA journal_mode=DELETE", "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")
	for i := range 20 {
		exec(db, "INSERT INTO t (v) VALUES ('rollback "+strconv.Itoa(i)+"')")
	}
	exec(db, "PRAGMA temp_store=FILE", "PRAGMA cache_size=10",
		"CREATE TEMP TABLE tt AS WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 20000) SELECT i, hex(randomblob(32)) AS h FROM c",
		"CREATE INDEX temp.tt_h ON tt (h)",
		"DROP TABLE tt")
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode=WAL: %q, %v", mode, err)
	}
	for i := range 20 {
		exec(db, "INSERT INTO t (v) VALUES ('wal "+strconv.Itoa(i)+"')")
	}
	var busy, log, ckpt int
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &ckpt); err != nil || busy != 0 {
		t.Fatalf("wal_checkpoint(TRUNCATE): busy %d, %v", busy, err)
	}
	closeGen(g, db)

	g, db = open(true, queryRO)
	var n int
	var ic string
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 40 {
		t.Errorf("read-only reopen: %d rows, %v; want 40", n, err)
	}
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ic); err != nil || ic != "ok" {
		t.Errorf("integrity_check = %q, %v", ic, err)
	}
	closeGen(g, db)
	traceMark("end")

	// The workload reached every kind of file.
	seen := map[string]bool{}
	for _, c := range o.list() {
		seen[c.rel] = true
	}
	for _, op := range h.list() {
		seen[op] = true
	}
	for _, want := range []string{"x.db", "x.db-journal", "x.db-wal", "", "shmopen x.db-shm", "unlink x.db-journal", "dirsync ."} {
		if !seen[want] {
			label := want
			if label == "" {
				label = "a temporary file"
			}
			t.Errorf("the workload never reached %s", label)
		}
	}
}
