//go:build linux || darwin || windows

package rootvfs

import (
	"context"
	"os"
	"slices"
	"testing"

	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
)

// TestTempFiles runs a workload that needs temporary files: a temporary
// table, an index on it large enough for the sorter to spill, and a
// statement journal. Every temporary file lives in the temporary directory,
// unlinked while open, and none appears in the workspace directory.
func TestTempFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	e := newEnv(t, fixture(1))
	o := traceOpens(t)
	_, db := e.openDB(t, e.db, false, 1)
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := func(stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := c.ExecContext(ctx, s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	tmpEntries := func() int {
		t.Helper()
		ents, err := os.ReadDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		return len(ents)
	}

	run(
		"CREATE TEMP TABLE tt (a INTEGER, b BLOB)",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 30000) INSERT INTO tt SELECT i, randomblob(80) FROM c",
		"CREATE INDEX temp.tt_b ON tt (b)",
		"CREATE TABLE s (id INTEGER PRIMARY KEY, u INTEGER UNIQUE, pad BLOB)",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 1000) INSERT INTO s SELECT i, i, randomblob(500) FROM c",
		"BEGIN",
		"INSERT INTO t (v) VALUES ('in the transaction')",
		"UPDATE s SET pad = randomblob(500)",
	)
	// The pages of s are in the rollback journal already, so the next
	// statement saves them in its statement journal, more than it keeps in
	// memory. The last row's new value collides, and the statement rolls
	// back from that journal.
	if _, err := c.ExecContext(ctx, "UPDATE s SET pad = randomblob(500), u = CASE WHEN id = 1000 THEN 100001 ELSE u + 100000 END"); sqliteCode(err) != lib.SQLITE_CONSTRAINT {
		t.Fatalf("UPDATE = %v, want a constraint error", err)
	}
	if n := tmpEntries(); n != 0 {
		t.Errorf("the temporary directory holds %d entries while files are open", n)
	}
	rootvfstest.Audit(t, OpenDescriptors, e.root, tmp)
	run("COMMIT")
	var n int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM s WHERE u > 100000").Scan(&n); err != nil || n != 0 {
		t.Errorf("rows changed by the failed UPDATE = %d, %v; want 0", n, err)
	}
	c.Close()
	db.Close()

	var types []int32
	for _, call := range o.list() {
		if call.rel == "" {
			typ := call.flags & typeMask
			if !slices.Contains(types, typ) {
				types = append(types, typ)
			}
		}
	}
	for _, want := range []int32{lib.SQLITE_OPEN_TEMP_DB, lib.SQLITE_OPEN_TEMP_JOURNAL, lib.SQLITE_OPEN_SUBJOURNAL} {
		if !slices.Contains(types, want) {
			t.Errorf("no temporary file of type %#x was opened; types %#x", want, types)
		}
	}
	if n := tmpEntries(); n != 0 {
		t.Errorf("the temporary directory holds %d entries after close", n)
	}
	ents, err := os.ReadDir(e.root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range ents {
		names = append(names, d.Name())
	}
	if !slices.Equal(names, []string{"x.db"}) {
		t.Errorf("the workspace directory holds %q, want only x.db", names)
	}
}
