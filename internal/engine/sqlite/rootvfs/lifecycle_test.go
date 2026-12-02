//go:build linux || darwin || windows

package rootvfs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lib "modernc.org/sqlite/lib"
)

// TestLifecycleCloseWhileConnecting holds a Connect at the test hook while
// the generation closes: teardown waits for it, and no callback reaches the
// VFS after it is unregistered.
func TestLifecycleCloseWhileConnecting(t *testing.T) {
	e := newEnv(t, fixture(1))
	g, db := e.openDB(t, e.db, false, 1)

	var (
		afterClose atomic.Bool // set once teardown has finished
		late       atomic.Int64
	)
	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	SetTestHook(func(op Op, name string) {
		if afterClose.Load() {
			late.Add(1)
		}
		if op == OpConnect {
			once.Do(func() {
				close(reached)
				<-release
			})
		}
	})
	defer SetTestHook(nil)

	connErr := make(chan error, 1)
	go func() {
		c, err := db.Conn(context.Background())
		if err == nil {
			c.Close()
		}
		connErr <- err
	}()
	<-reached
	db.Close()
	g.Close()
	time.Sleep(20 * time.Millisecond)
	if isClosed(g.Closed()) {
		t.Fatal("teardown finished while a Connect was in progress")
	}
	if findVFS(g.Name()) == 0 {
		t.Fatal("VFS unregistered while a Connect was in progress")
	}
	close(release)
	waitClosed(t, g.Closed())
	afterClose.Store(true)
	<-connErr
	if findVFS(g.Name()) != 0 {
		t.Error("VFS still registered after teardown")
	}
	time.Sleep(20 * time.Millisecond)
	if n := late.Load(); n != 0 {
		t.Errorf("%d callbacks reached the VFS after teardown", n)
	}
	if n := g.openFiles.Load(); n != 0 {
		t.Errorf("%d files open after teardown", n)
	}
}

// TestLifecycleConnectAfterClose checks that a new physical connection is
// refused once Close has started, even while an open connection keeps the
// generation alive.
func TestLifecycleConnectAfterClose(t *testing.T) {
	e := newEnv(t, fixture(1))
	g, db := e.openDB(t, e.db, false, 2)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	cn, err := g.Connector(g.DSN(queryRW))
	if err != nil {
		t.Fatal(err)
	}
	g.Close()
	if isClosed(g.Closed()) {
		t.Fatal("teardown finished while a connection was open")
	}
	if c, err := cn.Connect(context.Background()); !errors.Is(err, errClosing) {
		if c != nil {
			c.Close()
		}
		t.Fatalf("Connect after Close = %v, want errClosing", err)
	}
	db.Close()
	waitClosed(t, g.Closed())
}

// TestLifecyclePanicContained makes the test hook panic inside xAccess. The
// callback returns SQLITE_IOERR, and the connection keeps working.
func TestLifecyclePanicContained(t *testing.T) {
	e := newEnv(t, fixture(2))
	_, db := e.openDB(t, e.db, true, 1)
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	var panics atomic.Int64
	SetTestHook(func(op Op, name string) {
		if op == OpStat {
			panics.Add(1)
			panic("injected")
		}
	})
	var n int
	err := db.QueryRow("SELECT count(*) FROM t").Scan(&n)
	SetTestHook(nil)
	if sqliteCode(err) != lib.SQLITE_IOERR {
		t.Errorf("query with a panicking callback = %v, want SQLITE_IOERR", err)
	}
	if panics.Load() == 0 {
		t.Fatal("the query made no xAccess call")
	}
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil || n != 2 {
		t.Errorf("query after the panic = %d, %v; want 2", n, err)
	}
}

// TestLifecycleGrowthAndIdleClose grows the pool to four connections, then
// lets them close for idleness: the generation's open files follow.
func TestLifecycleGrowthAndIdleClose(t *testing.T) {
	e := newEnv(t, fixture(1))
	g, db := e.openDB(t, e.db, true, 4)
	db.SetConnMaxIdleTime(50 * time.Millisecond)
	ctx := context.Background()
	var conns []interface{ Close() error }
	for range 4 {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	if n := db.Stats().OpenConnections; n != 4 {
		t.Fatalf("%d connections open, want 4", n)
	}
	if n := g.openFiles.Load(); n != 4 {
		t.Fatalf("%d files open, want 4", n)
	}
	for _, c := range conns {
		c.Close()
	}
	deadline := time.Now().Add(10 * time.Second)
	for db.Stats().OpenConnections != 0 || g.openFiles.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("after idling: %d connections and %d files open, want 0", db.Stats().OpenConnections, g.openFiles.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(OpenDescriptors()); n != 1 {
		t.Errorf("%d descriptors held after the idle close, want only the held parent", n)
	}
}
