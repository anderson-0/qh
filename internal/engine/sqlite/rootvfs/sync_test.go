//go:build linux || darwin

package rootvfs

import (
	"context"
	"runtime"
	"sync"
	"testing"
)

// TestSyncKinds counts the sync calls of rollback-mode commits, which follow
// the pinned native build: plain fsync by default; with PRAGMA
// fullfsync=ON, F_FULLFSYNC on macOS and still fsync on Linux.
func TestSyncKinds(t *testing.T) {
	e := newEnv(t, fixture(1))
	_, db := e.openDB(t, e.db, false, 1)
	var (
		mu    sync.Mutex
		calls map[string]int
	)
	f := func(call string) {
		mu.Lock()
		calls[call]++
		mu.Unlock()
	}
	syncTrace.Store(&f)
	defer syncTrace.Store(nil)

	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	commits := func() map[string]int {
		t.Helper()
		mu.Lock()
		calls = map[string]int{}
		mu.Unlock()
		for range 10 {
			if _, err := c.ExecContext(ctx, "INSERT INTO t (v) VALUES ('x')"); err != nil {
				t.Fatal(err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		return calls
	}

	if got := commits(); got["fullfsync"] != 0 || got["fsync"] == 0 {
		t.Errorf("default commits made %v, want fsync only", got)
	}
	if _, err := c.ExecContext(ctx, "PRAGMA fullfsync = ON"); err != nil {
		t.Fatal(err)
	}
	got := commits()
	switch runtime.GOOS {
	case "darwin":
		if got["fullfsync"] == 0 {
			t.Errorf("commits with fullfsync=ON made %v, want F_FULLFSYNC calls", got)
		}
	default:
		if got["fullfsync"] != 0 || got["fsync"] == 0 {
			t.Errorf("commits with fullfsync=ON made %v, want fsync only", got)
		}
	}
}
