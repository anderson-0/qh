//go:build linux || darwin

package rootvfs

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
)

// TestGCStress runs the collector as often as it can for 20 s, with
// GOGC=1 and a goroutine forcing collections, while connections come and go:
// the pool grows under concurrent readers and idle connections close after
// 5 ms. A connection of another generation holds SHARED throughout, and
// another process probes it. The lock is never lost, no call fails, and
// every descriptor is released at the end. It runs only with
// QH_ROOTVFS_LONG=1.
func TestGCStress(t *testing.T) {
	shmLong(t)
	const (
		run     = 20 * time.Second
		readers = 8
	)
	e := newEnv(t, fixture(100))
	probeMain(t, e.db) // start the helpers' process-wide state before counting descriptors
	fds := processDescriptors(t)
	ctx := context.Background()

	hg, hdb := e.openDB(t, e.db, false, 1)
	holder, err := hdb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	holdLock(t, holder, "shared")
	g, db := e.openDB(t, e.db, true, readers)
	db.SetConnMaxIdleTime(5 * time.Millisecond)
	var connects atomic.Int64
	SetTestHook(func(op Op, _ string) {
		if op == OpConnect {
			connects.Add(1)
		}
	})
	t.Cleanup(func() { SetTestHook(nil) })

	defer debug.SetGCPercent(debug.SetGCPercent(1))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	})
	errs := make(chan error, readers)
	for range readers {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				var n int
				if err := db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 100 {
					errs <- fmt.Errorf("read: %d rows, %v", n, err)
					return
				}
				time.Sleep(time.Duration(rand.IntN(10_000)) * time.Microsecond)
			}
		})
	}

	deadline := time.Now().Add(run)
	probes := 0
	for time.Now().Before(deadline) && len(errs) == 0 {
		// The shared range stays read-locked. A reader that is taking SHARED
		// read-locks the pending byte for a moment, so "R - R" is fine too.
		if got := probeMain(t, e.db); got != "- - R" && got != "R - R" {
			t.Errorf("probe %d: another process sees %q, want the shared lock", probes, got)
		}
		if probes%4 == 0 {
			if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "exclusive"}); len(lines) != 1 || lines[0] != "rc 5" {
				t.Errorf("probe %d: native BEGIN EXCLUSIVE: %q, want rc 5", probes, lines)
			}
		}
		probes++
		time.Sleep(250 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	st := db.Stats()
	t.Logf("%d probes, %d connections opened, %d closed idle", probes, connects.Load(), st.MaxIdleTimeClosed)
	if st.MaxIdleTimeClosed == 0 || connects.Load() <= readers {
		t.Error("the pool did not grow and shrink during the run")
	}

	if _, err := holder.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	holder.Close()
	for _, c := range []struct {
		g  *Gen
		db interface{ Close() error }
	}{{g, db}, {hg, hdb}} {
		c.db.Close()
		c.g.Close()
		waitClosed(t, c.g.Closed())
	}
	if n := pendingCount(); n != 0 {
		t.Errorf("%d closes still deferred", n)
	}
	if d := OpenDescriptors(); len(d) != 0 {
		t.Errorf("descriptors still held: %v", d)
	}
	if got := processDescriptors(t); got != fds {
		t.Errorf("%d process descriptors at the end, %d at the start", got, fds)
	}
	if got := probeMain(t, e.db); got != "- - -" {
		t.Errorf("after the release another process sees %q, want no locks", got)
	}
}
