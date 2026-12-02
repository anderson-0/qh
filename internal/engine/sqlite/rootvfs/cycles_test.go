//go:build linux || darwin

package rootvfs

import (
	"context"
	"database/sql"
	"os"
	"testing"
)

// processDescriptors returns how many descriptors the process has open, as
// /dev/fd lists them.
func processDescriptors(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

// handleCounts returns how many generations and files the handle maps hold.
func handleCounts() (gensN, filesN int) {
	handleMu.RLock()
	defer handleMu.RUnlock()
	return len(gens), len(files)
}

// TestCycles opens a generation, queries it on two connections at once and
// closes it, again and again, alternating read-write and read-only. After
// each cycle the VFS name is unregistered; at the end the process holds the
// descriptors it held before, the handle maps are empty, and nothing is
// open or waiting to close. QH_ROOTVFS_LONG=1 runs 1,000 cycles; the default
// is 25.
func TestCycles(t *testing.T) {
	cycles := 25
	if os.Getenv("QH_ROOTVFS_LONG") == "1" && !testing.Short() {
		cycles = 1000
	}
	e := newEnv(t, fixture(10))
	ctx := context.Background()
	writes := 0
	cycle := func(i int) {
		t.Helper()
		ro := i%2 == 1
		g, err := Open(Config{Root: e.root, Path: e.db, ReadOnly: ro})
		if err != nil {
			t.Fatalf("cycle %d: Open: %v", i, err)
		}
		q := queryRW
		if ro {
			q = queryRO
		}
		cn, err := g.Connector(g.DSN(q))
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		db := sql.OpenDB(cn)
		db.SetMaxOpenConns(2)
		db.SetMaxIdleConns(2)
		var conns []*sql.Conn
		for range 2 {
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
			conns = append(conns, c)
		}
		for _, c := range conns {
			var n int
			if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 10+writes {
				t.Fatalf("cycle %d: count %d, %v; want %d", i, n, err, 10+writes)
			}
		}
		if !ro {
			if _, err := conns[0].ExecContext(ctx, "INSERT INTO t (v) VALUES ('cycle')"); err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
			writes++
		}
		for _, c := range conns {
			c.Close()
		}
		if err := db.Close(); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		g.Close()
		waitClosed(t, g.Closed())
		if findVFS(g.Name()) != 0 {
			t.Fatalf("cycle %d: %s is still registered", i, g.Name())
		}
	}

	cycle(0) // the first cycle may start process-wide state, such as the poller
	fds := processDescriptors(t)
	for i := 1; i <= cycles; i++ {
		cycle(i)
	}
	if got := processDescriptors(t); got != fds {
		t.Errorf("%d process descriptors after %d cycles, %d before", got, cycles, fds)
	}
	if g, f := handleCounts(); g != 0 || f != 0 {
		t.Errorf("handle maps hold %d generations and %d files, want none", g, f)
	}
	if d := OpenDescriptors(); len(d) != 0 {
		t.Errorf("descriptors still held: %v", d)
	}
	if n := pendingCount(); n != 0 {
		t.Errorf("%d closes still deferred", n)
	}
}
