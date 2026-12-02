//go:build linux

package rootvfs

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
)

// useScheme makes the files the test opens use the POSIX scheme when posix
// is true, and OFD locks otherwise, until the test ends. Each test uses
// files of its own, so files of one identity never mix the two kinds.
func useScheme(t *testing.T, posix bool) {
	t.Helper()
	prev := forcePOSIX.Load()
	SetLockSchemeForTest(posix)
	t.Cleanup(func() { SetLockSchemeForTest(prev) })
}

// schemeName names the scheme useScheme selects.
func schemeName(posix bool) string {
	if posix {
		return "posix"
	}
	return "ofd"
}

// TestLockSchemeLinux checks that Linux files use OFD locks unless the POSIX
// scheme is forced, and that the kernel holds locks of that kind: testing
// for a conflict from another descriptor of this process reports an OFD
// lock's owner as pid -1 and a POSIX lock's as this process.
func TestLockSchemeLinux(t *testing.T) {
	for _, posix := range []bool{false, true} {
		t.Run(schemeName(posix), func(t *testing.T) {
			useScheme(t, posix)
			e := newEnv(t, fixture(3))
			ctx := context.Background()
			g, db := e.openDB(t, e.db, false, 1)
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			holdLock(t, c, "shared")

			want, wantPid := schemeOFD, int32(-1)
			if posix {
				want, wantPid = schemePOSIX, int32(os.Getpid())
			}
			if got := dbScheme(t, g); got != want {
				t.Fatalf("scheme %d, want %d", got, want)
			}

			// In the POSIX case, closing this descriptor drops the
			// process's locks on the file, so it stays open until the
			// transaction has ended.
			fd, err := unix.Open(e.db, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fd)
			lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart, Start: sharedFirst, Len: sharedSize}
			if err := unix.FcntlFlock(uintptr(fd), unix.F_OFD_GETLK, &lk); err != nil {
				t.Fatal(err)
			}
			if lk.Type != unix.F_RDLCK || lk.Pid != wantPid {
				t.Errorf("shared range: lock type %d owned by pid %d, want a read lock (%d) owned by %d", lk.Type, lk.Pid, unix.F_RDLCK, wantPid)
			}
			if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestLockSurvivesOtherClose opens and closes another descriptor of a
// database file while a connection holds SHARED on it through OFD locks.
// The close leaves the lock in place, which is why OFD files need no
// deferred closes: another process still sees the shared range locked, and
// a native BEGIN EXCLUSIVE gets SQLITE_BUSY.
func TestLockSurvivesOtherClose(t *testing.T) {
	useScheme(t, false)
	e := newEnv(t, fixture(3))
	ctx := context.Background()
	g, db := e.openDB(t, e.db, false, 1)
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	holdLock(t, c, "shared")
	if s := dbScheme(t, g); s != schemeOFD {
		t.Fatalf("scheme %d, want OFD locks (%d)", s, schemeOFD)
	}

	f, err := os.Open(e.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := probeMain(t, e.db); got != "- - R" {
		t.Errorf("after another descriptor closed, another process sees %q, want the shared lock", got)
	}
	if lines := rootvfstest.RunHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: e.db, Mode: "exclusive"}); len(lines) != 1 || lines[0] != "rc 5" {
		t.Errorf("native BEGIN EXCLUSIVE: %q, want rc 5", lines)
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if n := pendingCount(); n != 0 {
		t.Errorf("%d closes deferred, want none", n)
	}
	if got := probeMain(t, e.db); got != "- - -" {
		t.Errorf("after the commit another process sees %q, want no locks", got)
	}
}

// TestLockWritersInterleave runs four connections of this process and a
// native writer in another process against one rollback-mode database at
// once. Every commit lands, and the database stays intact.
func TestLockWritersInterleave(t *testing.T) {
	const perConn, native = 25, 100
	e := newEnv(t, fixture(3))
	ctx := context.Background()
	_, db := e.openDB(t, e.db, false, 4)

	h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Rows: native, Busy: 5 * time.Second, Retry: true})
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := db.Conn(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			for i := range perConn {
				for {
					_, err = c.ExecContext(ctx, "INSERT INTO t (v) VALUES (?)", fmt.Sprintf("w%d-%d", w, i))
					if code := sqliteCode(err); code != 5 && code != 6 {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if err != nil {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if lines := h.Wait(t); len(lines) != 1 || lines[0] != fmt.Sprintf("done %d", native) {
		t.Fatalf("native writer: %q", lines)
	}

	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if want := 3 + 4*perConn + native; n != want {
		t.Errorf("%d rows, want %d", n, want)
	}
	var ic string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&ic); err != nil || ic != "ok" {
		t.Errorf("integrity_check = %q, %v", ic, err)
	}
}

// TestLocksOtherScheme runs the lock tests again under the scheme this run
// does not use by default (QH_ROOTVFS_TEST_LOCKS), so one run covers both
// OFD locks and their POSIX fallback.
func TestLocksOtherScheme(t *testing.T) {
	posix := !forcePOSIX.Load()
	t.Run(schemeName(posix), func(t *testing.T) {
		useScheme(t, posix)
		t.Run("LockBytes", TestLockBytes)
		t.Run("LocksSurviveCloses", TestLocksSurviveCloses)
		t.Run("LockSharedBlocksWriter", TestLockSharedBlocksWriter)
		t.Run("LockWritersInterleave", TestLockWritersInterleave)
		t.Run("LockPending", TestLockPending)
		t.Run("LockDowngrade", TestLockDowngrade)
	})
}
