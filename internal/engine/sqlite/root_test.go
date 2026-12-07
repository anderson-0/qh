package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"modernc.org/libc"
	sqlitelib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine"
	"github.com/anderson-0/qh/internal/engine/enginetest"
	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs"
	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/sqliteuri"
	"github.com/anderson-0/qh/internal/testutil"
)

func TestFileRoot(t *testing.T) {
	served := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	inside := testutil.SQLiteFixture(t)
	root := filepath.Dir(inside)
	outside := testutil.SQLiteFixture(t)
	// t.TempDir directories are siblings, so this walks from inside the root to the other fixture.
	traversal := filepath.Join(root, "..", "..", filepath.Base(filepath.Dir(filepath.Dir(outside))), "with space", "shop.db")
	escapes := []string{outside, traversal, "/etc/hosts"}
	link := filepath.Join(root, "escape.db")
	switch err := os.Symlink(outside, link); {
	case err == nil:
		escapes = append(escapes, link)
	case runtime.GOOS == "windows":
		// Windows needs a privilege or developer mode for symbolic links.
		t.Logf("symlink escape not checked: %v", err)
	default:
		t.Fatal(err)
	}
	open := func(dsn string) error {
		c, err := Engine{}.Open(context.Background(), engine.ConnSpec{ID: "x", DSN: dsn, Mode: engine.ModeRO, PoolSize: 1, FileRoot: root})
		if err == nil {
			c.Close()
		}
		return err
	}
	if err := open(inside); served && err != nil {
		t.Fatalf("inside root: %v", err)
	} else if !served {
		// The lexical check still runs first; files inside are refused.
		wantErr(t, "inside root", err, unsupportedErr())
	}
	for _, dsn := range escapes {
		err := open(dsn)
		if !served && dsn == link && err != nil && err.Error() == unsupportedErr().Error() {
			continue // the link is inside the root by name; only the VFS follows it
		}
		if err == nil || !strings.HasPrefix(err.Error(), "error[invalid]: sqlite path is outside the allowed directory") {
			t.Errorf("%s: %v", dsn, err)
		}
	}
}

// needRoot skips t where the engine refuses SQLite files under a FileRoot.
func needRoot(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("sqlite: server-mode SQLite files are refused on " + runtime.GOOS + " (" + rootvfs.ErrUnsupported.Error() + ")")
	}
}

// rootEnv is one test's directories: a --sqlite-root stand-in holding the
// workspace directory under test, with the fixture database, and a sibling
// workspace, and a directory outside both. The sibling and the outside
// directory hold sentinels. A tripwire watches all three, and at the end of
// the test the sentinels, the tripwire and the descriptors the VFS holds are
// checked.
type rootEnv struct {
	root string // the workspace directory, FileRoot
	sib  string // a sibling workspace
	out  string // a directory outside --sqlite-root
	db   string // root/shop.db
}

// newRootEnv creates the directories under t.TempDir(). setup, run before
// the tripwire is installed, may create files with the default VFS.
func newRootEnv(t *testing.T, setup func(t *testing.T, e *rootEnv)) *rootEnv {
	t.Helper()
	needRoot(t)
	return newRootEnvIn(t, t.TempDir(), setup)
}

// newRootEnvIn is newRootEnv under base, for tests that need short paths
// (Unix socket names are limited to about 100 bytes).
func newRootEnvIn(t *testing.T, base string, setup func(t *testing.T, e *rootEnv)) *rootEnv {
	t.Helper()
	needRoot(t)
	e := &rootEnv{
		root: filepath.Join(base, "sqlite", "ws"),
		sib:  filepath.Join(base, "sqlite", "wsb"),
		out:  filepath.Join(base, "outside"),
	}
	e.db = testutil.SQLiteFixtureIn(t, e.root)
	for _, d := range []string{e.sib, e.out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if setup != nil {
		setup(t, e)
	}
	sn := rootvfstest.PlantSentinels(t, e.sib, e.out)
	tw := rootvfstest.InstallTripwire(t, e.root, e.sib, e.out)
	t.Cleanup(func() {
		tw.Check(t)
		sn.Check(t)
		rootvfstest.Audit(t, rootvfs.OpenDescriptors, e.root, os.TempDir())
	})
	return e
}

// open opens dsn under the env's workspace directory. The connection is
// closed at the end of the test.
func (e *rootEnv) open(t *testing.T, dsn string, mode engine.Mode, pool int) (*conn, error) {
	t.Helper()
	c, err := Engine{}.Open(context.Background(), engine.ConnSpec{ID: "x", DSN: dsn, Mode: mode, PoolSize: pool, FileRoot: e.root})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { c.Close() })
	return c.(*conn), nil
}

// mustOpen is open that fails t on an error.
func (e *rootEnv) mustOpen(t *testing.T, dsn string, mode engine.Mode, pool int) *conn {
	t.Helper()
	c, err := e.open(t, dsn, mode, pool)
	if err != nil {
		t.Fatalf("open %s (%s): %v", dsn, mode, err)
	}
	return c
}

// nativeExec opens path with the default VFS and runs stmts. Call it before
// the tripwire is installed.
func nativeExec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteuri.File(path, "mode=rwc"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// wantErr fails t unless err is exactly want: the same text and category,
// and no wrapped cause.
func wantErr(t *testing.T, what string, err, want error) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s: no error, want %q", what, want)
	case err.Error() != want.Error():
		t.Errorf("%s: %q, want %q", what, err, want)
	case qerr.From(err).Category != qerr.From(want).Category:
		t.Errorf("%s: category %s, want %s", what, qerr.From(err).Category, qerr.From(want).Category)
	case errors.Unwrap(err) != nil:
		t.Errorf("%s: wraps %v", what, errors.Unwrap(err))
	}
}

var queryOpts = engine.QueryOpts{MaxRows: 100, Timeout: 10 * time.Second}

// scalar runs q on c, bypassing the classifier, and returns its only value.
func scalar(t *testing.T, c *conn, q string) string {
	t.Helper()
	r, err := c.run(context.Background(), q, queryOpts)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
		t.Fatalf("%s: %+v", q, r)
	}
	return r.Rows[0][0].Text
}

// vfsRegistered reports whether SQLite finds a VFS called name.
func vfsRegistered(t *testing.T, name string) bool {
	t.Helper()
	tls := libc.NewTLS()
	defer tls.Close()
	z, err := libc.CString(name)
	if err != nil {
		t.Fatal(err)
	}
	defer libc.Xfree(tls, z)
	return sqlitelib.Xsqlite3_vfs_find(tls, z) != 0
}

// genSeq returns the number in the VFS name of c's generation, qhroot-<n>.
// Generations are numbered in the order they are opened.
func genSeq(t *testing.T, c *conn) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(strings.TrimPrefix(c.gen.Name(), "qhroot-"), 10, 64)
	if err != nil {
		t.Fatalf("VFS name %q: %v", c.gen.Name(), err)
	}
	return n
}

// waitClosed waits for a generation's teardown to finish.
func waitClosed(t *testing.T, g *rootvfs.Gen) {
	t.Helper()
	select {
	case <-g.Closed():
	case <-time.After(15 * time.Second):
		t.Fatalf("teardown of %s did not finish", g.Name())
	}
}

// Local mode registers no VFS: no generation is opened between two rooted
// opens, whatever local connections do in between.
func TestRootLocalModeRegistersNoVFS(t *testing.T) {
	e := newRootEnv(t, nil)
	first := e.mustOpen(t, e.db, engine.ModeRO, 1)

	ctx := context.Background()
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		lc, err := Engine{}.Open(ctx, engine.ConnSpec{ID: "x", DSN: testutil.SQLiteFixture(t), Mode: mode, PoolSize: 2})
		if err != nil {
			t.Fatal(err)
		}
		local := lc.(*conn)
		if local.gen != nil {
			t.Errorf("%s: local connection has a VFS generation", mode)
		}
		if _, err := local.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := local.Introspect(ctx); err != nil {
			t.Fatal(err)
		}
		local.Close()
	}

	second := e.mustOpen(t, e.db, engine.ModeRO, 1)
	if a, b := genSeq(t, first), genSeq(t, second); b != a+1 {
		t.Errorf("rooted opens got %s and %s: a VFS was registered in between", first.gen.Name(), second.gen.Name())
	}
}

// The engine conformance suite passes under a FileRoot, with the same golden
// schema output.
func TestConformanceUnderRoot(t *testing.T) {
	needRoot(t)
	enginetest.Run(t, enginetest.Harness{
		Engine: Engine{},
		Setup: func(t *testing.T) (engine.ConnSpec, engine.ConnSpec) {
			path := testutil.SQLiteFixture(t)
			root := filepath.Dir(path)
			return engine.ConnSpec{ID: "ro", Version: 1, Engine: "sqlite", DSN: path, Mode: engine.ModeRO, PoolSize: 2, FileRoot: root},
				engine.ConnSpec{ID: "rw", Version: 1, Engine: "sqlite", DSN: "sqlite://" + path, Mode: engine.ModeRW, PoolSize: 2, FileRoot: root}
		},
		SlowQuery: "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c",
		ReadOnlyEscapes: []string{
			"ATTACH DATABASE 'qh-attach-check.db' AS other",
			"VACUUM INTO 'qh-vacuum-check.db'",
			"PRAGMA query_only = 0",
			"EXPLAIN PRAGMA query_only = 0",
		},
		GoldenPrefix: "sqlite",
	})
	for _, f := range []string{"qh-attach-check.db", "qh-vacuum-check.db"} {
		if _, err := os.Stat(f); err == nil {
			os.Remove(f)
			t.Errorf("%s was created", f)
		}
	}
}

// A writer waits for another connection's write lock, up to the busy
// timeout, instead of failing at once.
func TestRootBusyTimeout(t *testing.T) {
	e := newRootEnv(t, nil)
	c := e.mustOpen(t, e.db, engine.ModeRW, 2)
	ctx := context.Background()
	hold, err := c.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if _, err := hold.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	const wait = 300 * time.Millisecond
	released := make(chan error, 1)
	go func() {
		time.Sleep(wait)
		_, err := hold.ExecContext(ctx, "ROLLBACK")
		released <- err
	}()
	start := time.Now()
	if _, err := c.Query(ctx, "INSERT INTO users (id, email) VALUES (98, 'busy@example.com')", queryOpts); err != nil {
		t.Fatalf("insert behind a write lock: %v", err)
	}
	if d := time.Since(start); d < wait*3/4 {
		t.Errorf("insert finished after %v, before the lock was released", d)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// A WAL database serves concurrent readers, through a read-only generation,
// beside a writer, through a read-write generation.
func TestRootWALReadersAndWriter(t *testing.T) {
	e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
		nativeExec(t, e.db, "PRAGMA journal_mode=WAL", "CREATE TABLE w (id INTEGER PRIMARY KEY)")
	})
	rw := e.mustOpen(t, e.db, engine.ModeRW, 1)
	ro := e.mustOpen(t, e.db, engine.ModeRO, 3)
	ctx := context.Background()
	const rows = 50

	var done atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 3 {
		wg.Go(func() {
			last := -1
			for !done.Load() {
				r, err := ro.Query(ctx, "SELECT count(*) FROM w", engine.QueryOpts{MaxRows: 1, ReadOnly: true, Timeout: 10 * time.Second})
				if err != nil {
					errs <- err
					return
				}
				n, _ := strconv.Atoi(r.Rows[0][0].Text)
				if n < last {
					errs <- errors.New("a reader saw the row count go back from " + strconv.Itoa(last) + " to " + strconv.Itoa(n))
					return
				}
				last = n
			}
		})
	}
	for i := range rows {
		if _, err := rw.Query(ctx, "INSERT INTO w (id) VALUES ("+strconv.Itoa(i+1)+")", queryOpts); err != nil {
			t.Error(err)
			break
		}
	}
	done.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := scalar(t, ro, "SELECT count(*) FROM w"); n != strconv.Itoa(rows) {
		t.Errorf("count = %s, want %d", n, rows)
	}
	if s := scalar(t, ro, "PRAGMA journal_mode"); s != "wal" {
		t.Errorf("journal_mode = %s", s)
	}
	if s := scalar(t, ro, "PRAGMA integrity_check"); s != "ok" {
		t.Errorf("integrity_check = %s", s)
	}
}

// A zero-length -wal beside a rollback database counts as absent, as it does
// natively: reads and writes work.
func TestRootEmptyWALBesideRollback(t *testing.T) {
	e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
		if err := os.WriteFile(e.db+"-wal", nil, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	ro := e.mustOpen(t, e.db, engine.ModeRO, 1)
	if n := scalar(t, ro, "SELECT count(*) FROM users"); n != "3" {
		t.Errorf("users = %s", n)
	}
	rw := e.mustOpen(t, e.db, engine.ModeRW, 1)
	if _, err := rw.Query(context.Background(), "INSERT INTO users (id, email) VALUES (97, 'wal@example.com')", queryOpts); err != nil {
		t.Fatal(err)
	}
	if s := scalar(t, rw, "PRAGMA journal_mode"); s != "delete" {
		t.Errorf("journal_mode = %s", s)
	}
	if n := scalar(t, ro, "SELECT count(*) FROM users"); n != "4" {
		t.Errorf("users after insert = %s", n)
	}
	if s := scalar(t, ro, "PRAGMA integrity_check"); s != "ok" {
		t.Errorf("integrity_check = %s", s)
	}
}

// Unclean DSNs open the database inside the workspace directory or give the
// fixed outside error.
func TestRootDSNForms(t *testing.T) {
	const literal = "..%2Fwsb" // a directory name, not an encoded ../wsb
	e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
		nativeExec(t, e.db, "CREATE TABLE mark (v TEXT)", "INSERT INTO mark VALUES ('ws')")
		lit := testutil.SQLiteFixtureIn(t, filepath.Join(e.root, literal))
		nativeExec(t, lit, "CREATE TABLE mark (v TEXT)", "INSERT INTO mark VALUES ('literal')")
		sib := testutil.SQLiteFixtureIn(t, e.sib)
		nativeExec(t, sib, "CREATE TABLE mark (v TEXT)", "INSERT INTO mark VALUES ('wsb')")
	})
	r := e.root
	opens := map[string]string{
		r + "/./shop.db":               "ws",
		r + "//shop.db":                "ws",
		r + "/a/../shop.db":            "ws",
		r + "/../ws/shop.db":           "ws",
		"sqlite://" + r + "/shop.db":   "ws",
		"file:" + r + "/shop.db":       "ws",
		"file://" + r + "/shop.db":     "ws",
		r + "/" + literal + "/shop.db": "literal",
	}
	refused := []string{
		r + "/../wsb/shop.db",
		r + "/a/../../wsb/shop.db",
		r + "/a/../../shop.db",
		"sqlite://" + r + "/../wsb/shop.db",
		"file:" + r + "/../wsb/shop.db",
		"../shop.db",
	}
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		for dsn, want := range opens {
			c, err := e.open(t, dsn, mode, 1)
			if err != nil {
				t.Errorf("%s (%s): %v", dsn, mode, err)
				continue
			}
			if got := scalar(t, c, "SELECT v FROM mark"); got != want {
				t.Errorf("%s (%s) opened the %s database, want %s", dsn, mode, got, want)
			}
			c.Close()
		}
		for _, dsn := range refused {
			_, err := e.open(t, dsn, mode, 1)
			wantErr(t, dsn+" ("+string(mode)+")", err, outsideErr())
		}
	}
}

// Links that leave the workspace directory, or have absolute targets, are
// refused at the first open with one fixed error, byte for byte the same
// whether the target outside exists or not.
func TestRootRefusedLinks(t *testing.T) {
	type link struct {
		name string
		dsn  string // relative to the workspace directory
		// plant creates the links for target, "exist.db" or "missing.db".
		plant func(t *testing.T, e *rootEnv, target string)
	}
	symlink := func(t *testing.T, old, new string) {
		t.Helper()
		if err := os.Symlink(old, new); err != nil {
			t.Fatal(err)
		}
	}
	links := []link{
		{"absolute", "l.db", func(t *testing.T, e *rootEnv, target string) {
			symlink(t, filepath.Join(e.out, target), filepath.Join(e.root, "l.db"))
		}},
		{"relative outside", "l.db", func(t *testing.T, e *rootEnv, target string) {
			symlink(t, "../../outside/"+target, filepath.Join(e.root, "l.db"))
		}},
		{"into sibling", "l.db", func(t *testing.T, e *rootEnv, target string) {
			symlink(t, "../wsb/"+target, filepath.Join(e.root, "l.db"))
		}},
		{"absolute inside", "l.db", func(t *testing.T, e *rootEnv, target string) {
			in := "shop.db"
			if target == "missing.db" {
				in = "missing.db"
			}
			symlink(t, filepath.Join(e.root, in), filepath.Join(e.root, "l.db"))
		}},
		{"parent", "p/" + "l.db", func(t *testing.T, e *rootEnv, target string) {
			// p/l.db is outside/exist.db or outside/missing.db.
			if err := os.MkdirAll(filepath.Join(e.out, "p"), 0o755); err != nil {
				t.Fatal(err)
			}
			if target == "exist.db" {
				if err := os.WriteFile(filepath.Join(e.out, "p", "l.db"), []byte("outside"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			symlink(t, "../../outside/p", filepath.Join(e.root, "p"))
		}},
		{"chain of 10", "c0.db", func(t *testing.T, e *rootEnv, target string) {
			for i := range 9 {
				symlink(t, "c"+strconv.Itoa(i+1)+".db", filepath.Join(e.root, "c"+strconv.Itoa(i)+".db"))
			}
			symlink(t, "../../outside/"+target, filepath.Join(e.root, "c9.db"))
		}},
	}
	for _, l := range links {
		t.Run(l.name, func(t *testing.T) {
			var texts []string
			for _, target := range []string{"exist.db", "missing.db"} {
				e := newRootEnv(t, func(t *testing.T, e *rootEnv) { l.plant(t, e, target) })
				for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
					_, err := e.open(t, filepath.Join(e.root, l.dsn), mode, 1)
					wantErr(t, target+" ("+string(mode)+")", err, outsideErr())
					if err != nil {
						texts = append(texts, err.Error())
						if strings.Contains(err.Error(), e.out) || strings.Contains(err.Error(), e.sib) {
							t.Errorf("%s: the error names a path outside: %v", target, err)
						}
					}
				}
			}
			for _, s := range texts[1:] {
				if s != texts[0] {
					t.Errorf("errors differ: %q and %q", texts[0], s)
				}
			}
		})
	}
}

// Missing files, files of the wrong kind and a workspace directory that is a
// link get the fixed errors at the first open.
func TestRootRefusedOpens(t *testing.T) {
	e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
		if err := os.Link(e.db, filepath.Join(e.root, "linked.db")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(e.root, "dir.db"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.root, "file"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	missing := filepath.Join(e.root, "missing.db")
	secret := filepath.Join(e.root, "hunter2pw=x.db")
	for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
		m := " (" + string(mode) + ")"
		_, err := e.open(t, missing, mode, 1)
		wantErr(t, "missing database"+m, err, notFound(missing, nil))
		_, err = e.open(t, filepath.Join(e.root, "sub", "x.db"), mode, 1)
		wantErr(t, "missing directory"+m, err, notFound(filepath.Join(e.root, "sub", "x.db"), nil))
		_, err = e.open(t, filepath.Join(e.root, "file", "x.db"), mode, 1)
		wantErr(t, "file as a directory"+m, err, notFound(filepath.Join(e.root, "file", "x.db"), nil))
		_, err = e.open(t, secret, mode, 1)
		wantErr(t, "missing database with ="+m, err, notFound(secret, nil))
		_, err = e.open(t, filepath.Join(e.root, "linked.db"), mode, 1)
		wantErr(t, "hard-linked database"+m, err, fileKindErr())
		_, err = e.open(t, filepath.Join(e.root, "dir.db"), mode, 1)
		wantErr(t, "directory as database"+m, err, fileKindErr())
		_, err = e.open(t, e.root, mode, 1)
		wantErr(t, "the workspace directory itself"+m, err, outsideErr())
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("an open created the missing database")
	}

	// A missing workspace directory, and one that is a link to a directory.
	// The warning for the link names the workspace directory, never the
	// database.
	var logged bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	base := filepath.Dir(e.root)
	gone := filepath.Join(base, "gone")
	if err := os.Symlink("ws", filepath.Join(base, "wslink")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what, root string
		want       error
	}{
		{"missing workspace directory", gone, notFound(filepath.Join(gone, "shop.db"), nil)},
		{"workspace directory as a link", filepath.Join(base, "wslink"), outsideErr()},
		{"workspace directory as a file", filepath.Join(e.root, "file"), notFound(filepath.Join(e.root, "file", "shop.db"), nil)},
	} {
		_, err := Engine{}.Open(context.Background(), engine.ConnSpec{ID: "x", DSN: filepath.Join(c.root, "shop.db"), Mode: engine.ModeRO, PoolSize: 1, FileRoot: c.root})
		wantErr(t, c.what, err, c.want)
	}
	log := logged.String()
	if !strings.Contains(log, "dir="+filepath.Join(base, "wslink")+"\n") || strings.Count(log, "\n") != 1 {
		t.Errorf("warning for the linked workspace directory: %q", log)
	}
	if strings.Contains(log, "shop.db") {
		t.Errorf("the warning names the database: %q", log)
	}
}

// A lock that the operating system refuses with EPERM keeps its usual
// error: it is not reported as a file of the wrong kind.
func TestRootLockPermission(t *testing.T) {
	e := newRootEnv(t, nil)
	ctx := context.Background()
	c := e.mustOpen(t, e.db, engine.ModeRO, 1)
	rootvfs.SetLockFaultForTest(syscall.EPERM)
	defer rootvfs.SetLockFaultForTest(nil)

	_, err := c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true})
	if e := qerr.From(err); err == nil || e.Category != qerr.QueryError || err.Error() == fileKindErr().Error() {
		t.Errorf("query: %v", err)
	}
	_, err = c.Introspect(ctx)
	if e := qerr.From(err); err == nil || e.Category != qerr.QueryError || err.Error() == fileKindErr().Error() {
		t.Errorf("schema: %v", err)
	}
	_, err = e.open(t, e.db, engine.ModeRO, 1)
	if e := qerr.From(err); err == nil || e.Category != qerr.ConnectionFailed || err.Error() == fileKindErr().Error() {
		t.Errorf("open: %v", err)
	}

	// A file of the wrong kind still gets the file-kind error meanwhile.
	if err := os.Link(e.db, filepath.Join(e.root, "second")); err != nil {
		t.Fatal(err)
	}
	_, err = e.open(t, e.db, engine.ModeRO, 1)
	wantErr(t, "hard-linked database", err, fileKindErr())

	rootvfs.SetLockFaultForTest(nil)
	if err := os.Remove(filepath.Join(e.root, "second")); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, c, "SELECT count(*) FROM users"); n != "3" {
		t.Errorf("users = %s", n)
	}
}

// At pool growth, a database replaced by a link out of the workspace
// directory gets the fixed outside error, the same for an existing and a
// missing target, and a removed database gets the not-found error.
func TestRootRefusedAtGrowth(t *testing.T) {
	ctx := context.Background()
	query := func(c *conn) error {
		_, err := c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true, Timeout: 10 * time.Second})
		return err
	}
	// grow opens a pool of 2 and holds its first connection, so the next
	// query opens a second one after swap has run.
	grow := func(t *testing.T, e *rootEnv, swap func()) error {
		c := e.mustOpen(t, e.db, engine.ModeRO, 2)
		hold, err := c.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Close()
		swap()
		return query(c)
	}
	var texts []string
	for _, target := range []string{"exist.db", "missing.db"} {
		e := newRootEnv(t, nil)
		err := grow(t, e, func() {
			if err := os.Rename(e.db, e.db+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(e.out, target), e.db); err != nil {
				t.Fatal(err)
			}
		})
		wantErr(t, "link to "+target, err, outsideErr())
		if err != nil {
			texts = append(texts, err.Error())
		}
	}
	if len(texts) == 2 && texts[0] != texts[1] {
		t.Errorf("errors differ: %q and %q", texts[0], texts[1])
	}

	e := newRootEnv(t, nil)
	err := grow(t, e, func() {
		if err := os.Rename(e.db, e.db+".moved"); err != nil {
			t.Fatal(err)
		}
	})
	wantErr(t, "removed database", err, notFound(e.db, nil))
}

// Journal, WAL and shared-memory files that the VFS refuses during a
// statement give the same fixed errors through the schema tool as through a
// query.
func TestRootRefusedSidecars(t *testing.T) {
	ctx := context.Background()

	// A -wal with a second link is the wrong kind of file. It is planted
	// after the open, which reads the database and would refuse it there.
	t.Run("hard-linked wal", func(t *testing.T) {
		e := newRootEnv(t, nil)
		ro := e.mustOpen(t, e.db, engine.ModeRO, 1)
		rw := e.mustOpen(t, e.db, engine.ModeRW, 1)
		if err := os.WriteFile(e.db+"-wal", []byte("not a wal file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(e.db+"-wal", filepath.Join(e.root, "other")); err != nil {
			t.Fatal(err)
		}
		for _, c := range []*conn{ro, rw} {
			mode := " (rw)"
			if c.readOnly {
				mode = " (ro)"
			}
			_, err := c.Introspect(ctx)
			wantErr(t, "schema"+mode, err, fileKindErr())
			_, err = c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true})
			wantErr(t, "query"+mode, err, fileKindErr())
		}
		// At the next open, the same file is refused on the connect path.
		_, err := e.open(t, e.db, engine.ModeRO, 1)
		wantErr(t, "open", err, fileKindErr())
	})

	// A -wal symlink to an existing file inside the workspace directory
	// fails as it does natively: at the open it is not reported as a missing
	// database, and in a statement it is a query error. A -wal symlink that
	// leads outside counts as absent, like a dangling one, whether its
	// target exists or not.
	t.Run("symlinked wal", func(t *testing.T) {
		for _, target := range []string{"in", "missing", "../wsb/exist.db", "../wsb/missing.db", "../../outside/exist.db", "../../outside/missing.db"} {
			e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
				if err := os.WriteFile(filepath.Join(e.root, "in"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			})
			c := e.mustOpen(t, e.db, engine.ModeRO, 1)
			if err := os.Symlink(target, e.db+"-wal"); err != nil {
				t.Fatal(err)
			}
			_, oerr := e.open(t, e.db, engine.ModeRO, 1)
			_, qErr := c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true})
			if target != "in" {
				if oerr != nil || qErr != nil {
					t.Errorf("-wal -> %s: open %v, query %v; want both to work", target, oerr, qErr)
				}
				continue
			}
			if oerr == nil || oerr.Error() == notFound(e.db, nil).Error() || qerr.From(oerr).Category != qerr.ConnectionFailed {
				t.Errorf("open with -wal -> %s: %v", target, oerr)
			}
			if qErr == nil || qerr.From(qErr).Category != qerr.QueryError {
				t.Errorf("query with -wal -> %s: %v", target, qErr)
			}
		}
	})

	// The database is reached through an in-root link that moves to a second
	// directory after the first connection, so a second connection opens
	// the -shm file of b/shop.db through the workspace directory. Just before
	// that open, b becomes a link out of the workspace directory.
	t.Run("shm outside", func(t *testing.T) {
		var texts []string
		for _, target := range []string{"existdir", "missing.db"} {
			var a, b, link string
			e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
				a, b, link = filepath.Join(e.root, "a"), filepath.Join(e.root, "b"), filepath.Join(e.root, "link")
				for _, d := range []string{a, b} {
					nativeExec(t, testutil.SQLiteFixtureIn(t, d), "PRAGMA journal_mode=WAL")
				}
				if err := os.Symlink("a", link); err != nil {
					t.Fatal(err)
				}
			})
			c := e.mustOpen(t, filepath.Join(link, "shop.db"), engine.ModeRW, 2)
			hold, err := c.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("b", link); err != nil {
				t.Fatal(err)
			}
			var swapped atomic.Bool
			rootvfs.SetTestHook(func(op rootvfs.Op, name string) {
				if op == rootvfs.OpShmOpen && name == "b/shop.db-shm" && swapped.CompareAndSwap(false, true) {
					if err := os.Rename(b, b+".moved"); err != nil {
						t.Error(err)
					}
					if err := os.Symlink(filepath.Join(e.out, target), b); err != nil {
						t.Error(err)
					}
				}
			})
			_, err = c.Introspect(ctx)
			rootvfs.SetTestHook(nil)
			hold.Close()
			if !swapped.Load() {
				t.Fatal("the -shm open of b/shop.db never ran")
			}
			wantErr(t, "schema with -shm through a link to "+target, err, outsideErr())
			if err != nil {
				texts = append(texts, err.Error())
			}
		}
		if len(texts) == 2 && texts[0] != texts[1] {
			t.Errorf("errors differ: %q and %q", texts[0], texts[1])
		}
	})
}

// Closing a connection, failing to open one, and closing while a physical
// connection is being opened all unregister the generation's VFS and release
// its descriptors.
func TestRootTeardown(t *testing.T) {
	ctx := context.Background()
	noDescriptors := func(t *testing.T) {
		t.Helper()
		if fds := rootvfs.OpenDescriptors(); len(fds) != 0 {
			t.Errorf("descriptors still open: %v", fds)
		}
	}

	t.Run("close", func(t *testing.T) {
		e := newRootEnv(t, nil)
		c := e.mustOpen(t, e.db, engine.ModeRW, 2)
		if _, err := c.Query(ctx, "INSERT INTO users (id, email) VALUES (96, 'close@example.com')", queryOpts); err != nil {
			t.Fatal(err)
		}
		if !vfsRegistered(t, c.gen.Name()) {
			t.Fatal("the VFS is not registered while the connection is open")
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		waitClosed(t, c.gen)
		if vfsRegistered(t, c.gen.Name()) {
			t.Error("the VFS is still registered after Close")
		}
		noDescriptors(t)
	})

	t.Run("failed open", func(t *testing.T) {
		e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
			if err := os.Symlink(filepath.Join(e.out, "exist.db"), filepath.Join(e.root, "l.db")); err != nil {
				t.Fatal(err)
			}
		})
		before := e.mustOpen(t, e.db, engine.ModeRO, 1)
		before.Close()
		waitClosed(t, before.gen)
		_, err := e.open(t, filepath.Join(e.root, "l.db"), engine.ModeRO, 1)
		wantErr(t, "open", err, outsideErr())
		// The failed open had the next generation; its VFS is gone at once.
		failed := "qhroot-" + strconv.FormatUint(genSeq(t, before)+1, 10)
		if vfsRegistered(t, failed) {
			t.Errorf("%s is still registered after a failed open", failed)
		}
		after := e.mustOpen(t, e.db, engine.ModeRO, 1)
		if genSeq(t, after) != genSeq(t, before)+2 {
			t.Fatalf("generations %s and %s: the failed open was not the one in between", before.gen.Name(), after.gen.Name())
		}
		after.Close()
		waitClosed(t, after.gen)
		noDescriptors(t)
	})

	t.Run("close while connecting", func(t *testing.T) {
		e := newRootEnv(t, nil)
		c := e.mustOpen(t, e.db, engine.ModeRO, 2)
		hold, err := c.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		reached := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		rootvfs.SetTestHook(func(op rootvfs.Op, name string) {
			if op == rootvfs.OpConnect {
				once.Do(func() {
					close(reached)
					<-release
				})
			}
		})
		defer rootvfs.SetTestHook(nil)
		queried := make(chan error, 1)
		go func() {
			_, err := c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true, Timeout: 10 * time.Second})
			queried <- err
		}()
		select {
		case <-reached:
		case <-time.After(15 * time.Second):
			t.Fatal("the query never opened a connection")
		}
		hold.Close()
		closed := make(chan error, 1)
		go func() { closed <- c.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("Close: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close waited for the connection being opened")
		}
		if !vfsRegistered(t, c.gen.Name()) {
			t.Fatal("the VFS was unregistered while a connection was being opened")
		}
		close(release)
		waitClosed(t, c.gen)
		select {
		case <-queried:
		case <-time.After(15 * time.Second):
			t.Fatal("the query did not finish after the connection was released")
		}
		if vfsRegistered(t, c.gen.Name()) {
			t.Error("the VFS is still registered after teardown")
		}
		noDescriptors(t)
	})
}

// Where server-mode SQLite files are refused, a rooted open says so.
func TestRootUnsupportedPlatform(t *testing.T) {
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		t.Skip("server-mode SQLite files are served on " + runtime.GOOS)
	}
	path := testutil.SQLiteFixture(t)
	_, err := Engine{}.Open(context.Background(), engine.ConnSpec{ID: "x", DSN: path, Mode: engine.ModeRO, PoolSize: 1, FileRoot: filepath.Dir(path)})
	wantErr(t, "open", err, unsupportedErr())
}

// barrier runs change just before the VFS performs its nth root operation
// op on the root-relative name, and reports whether it ran. change runs
// inside an SQLite call, so it reports failures with t.Error.
func barrier(t *testing.T, op rootvfs.Op, name string, nth int, change func()) *atomic.Bool {
	t.Helper()
	ran := &atomic.Bool{}
	var seen atomic.Int32
	rootvfs.SetTestHook(func(o rootvfs.Op, n string) {
		if o == op && n == name && int(seen.Add(1)) == nth && ran.CompareAndSwap(false, true) {
			change()
		}
	})
	t.Cleanup(func() { rootvfs.SetTestHook(nil) })
	return ran
}

// withinTime runs f and fails t if it does not return within d.
func withinTime(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

// rename renames old to new, or reports the failure.
func rename(t *testing.T, old, new string) {
	t.Helper()
	if err := os.Rename(old, new); err != nil {
		t.Error(err)
	}
}

// link creates a symlink, or reports the failure.
func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Error(err)
	}
}

// intact opens path read-only under the env's workspace directory and
// checks that integrity_check is ok and that users holds rows rows.
func (e *rootEnv) intact(t *testing.T, path string, rows int) {
	t.Helper()
	c := e.mustOpen(t, path, engine.ModeRO, 1)
	if s := scalar(t, c, "PRAGMA integrity_check"); s != "ok" {
		t.Errorf("%s: integrity_check = %s", path, s)
	}
	if n := scalar(t, c, "SELECT count(*) FROM users"); n != strconv.Itoa(rows) {
		t.Errorf("%s: users = %s, want %d", path, n, rows)
	}
	c.Close()
}

// noOutsidePath fails t if err names a path outside the workspace
// directory.
func (e *rootEnv) noOutsidePath(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), e.out) || strings.Contains(err.Error(), e.sib)) {
		t.Errorf("%s: the error names a path outside: %v", what, err)
	}
}

// At each barrier on the database file, at the first open, at pool growth
// and when an idle connection is replaced, the database is swapped for a
// symlink to an existing and then a missing file outside the workspace
// directory. Before the walk the link is refused as outside; after it, the
// open refuses a link as the last element and the database is reported
// missing, as natively. Each pair of errors is the same, byte for byte,
// apart from the workspace directory each run has.
func TestRootBarrierMainSwap(t *testing.T) {
	ctx := context.Background()
	defer func(d time.Duration) { idleTime = d }(idleTime)
	idleTime = 50 * time.Millisecond
	query := func(c *conn) error {
		_, err := c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true, Timeout: 10 * time.Second})
		return err
	}
	barriers := []rootvfs.Op{rootvfs.OpConnect, rootvfs.OpLstat, rootvfs.OpFullPathEnd, rootvfs.OpOpenFile}
	want := func(op rootvfs.Op, e *rootEnv) error {
		if op == rootvfs.OpConnect || op == rootvfs.OpLstat {
			return outsideErr()
		}
		return notFound(e.db, nil)
	}
	swap := func(t *testing.T, e *rootEnv, target string) func() {
		return func() {
			rename(t, e.db, e.db+".moved")
			link(t, filepath.Join(e.out, target), e.db)
		}
	}
	targets := []string{"exist.db", "missing.db"}

	// The replacement pools open first and wait together until their idle
	// connection has closed.
	type idle struct {
		e *rootEnv
		c *conn
	}
	replace := map[rootvfs.Op][]idle{}
	for _, op := range barriers {
		for range targets {
			e := newRootEnv(t, nil)
			replace[op] = append(replace[op], idle{e, e.mustOpen(t, e.db, engine.ModeRO, 1)})
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for _, ps := range replace {
		for _, p := range ps {
			for p.c.db.Stats().OpenConnections != 0 {
				if time.Now().After(deadline) {
					t.Fatal("the idle connections did not close")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}

	for _, op := range barriers {
		for _, when := range []string{"first", "growth", "replacement"} {
			t.Run(string(op)+"/"+when, func(t *testing.T) {
				var texts []string
				for i, target := range targets {
					var (
						e   *rootEnv
						err error
						ran *atomic.Bool
					)
					switch when {
					case "first":
						e = newRootEnv(t, nil)
						ran = barrier(t, op, "shop.db", 1, swap(t, e, target))
						_, err = e.open(t, e.db, engine.ModeRO, 1)
					case "growth":
						e = newRootEnv(t, nil)
						c := e.mustOpen(t, e.db, engine.ModeRO, 4)
						for range 3 {
							hold, err := c.db.Conn(ctx)
							if err != nil {
								t.Fatal(err)
							}
							defer hold.Close()
						}
						ran = barrier(t, op, "shop.db", 1, swap(t, e, target))
						err = query(c)
					case "replacement":
						p := replace[op][i]
						e = p.e
						ran = barrier(t, op, "shop.db", 1, swap(t, e, target))
						err = query(p.c)
					}
					rootvfs.SetTestHook(nil)
					if !ran.Load() {
						t.Fatalf("%s: the barrier was never reached", target)
					}
					wantErr(t, target, err, want(op, e))
					e.noOutsidePath(t, target, err)
					if err != nil {
						// Each run has its own workspace directory.
						texts = append(texts, strings.ReplaceAll(err.Error(), e.root, "<root>"))
					}
					e.intact(t, e.db+".moved", 3)
				}
				if len(texts) == 2 && texts[0] != texts[1] {
					t.Errorf("errors differ: %q and %q", texts[0], texts[1])
				}
			})
		}
	}
}

// rootOutLink is a name in the workspace directory that leads out of it.
// name is relative to the workspace directory. real creates a database at
// name, which plant later replaces with the link, so that the name can be
// opened first and then changed under an open pool. plant creates the link
// for target, "exist" or "missing": what lies outside at its end exists or
// not.
type rootOutLink struct {
	kind  string
	name  string
	real  func(t *testing.T, e *rootEnv)
	plant func(t *testing.T, e *rootEnv, target string)
}

// outsideName is the outside sentinel file for target.
func outsideName(target string) string {
	if target == "exist" {
		return "exist.db"
	}
	return "missing.db"
}

// usersDB creates a database at rel with an empty users table.
func usersDB(rel string) func(t *testing.T, e *rootEnv) {
	return func(t *testing.T, e *rootEnv) {
		path := filepath.Join(e.root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		nativeExec(t, path, "CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT)")
	}
}

var rootOutLinks = []rootOutLink{
	{"absolute", "l.db", usersDB("l.db"), func(t *testing.T, e *rootEnv, target string) {
		link(t, filepath.Join(e.out, outsideName(target)), filepath.Join(e.root, "l.db"))
	}},
	{"relative", "l.db", usersDB("l.db"), func(t *testing.T, e *rootEnv, target string) {
		link(t, "../../outside/"+outsideName(target), filepath.Join(e.root, "l.db"))
	}},
	{"sibling", "l.db", usersDB("l.db"), func(t *testing.T, e *rootEnv, target string) {
		link(t, "../wsb/"+outsideName(target), filepath.Join(e.root, "l.db"))
	}},
	{"absolute inside", "l.db", usersDB("l.db"), func(t *testing.T, e *rootEnv, target string) {
		in := e.db
		if target != "exist" {
			in = filepath.Join(e.root, "missing.db")
		}
		link(t, in, filepath.Join(e.root, "l.db"))
	}},
	{"parent", "p/inner.db", usersDB("p/inner.db"), func(t *testing.T, e *rootEnv, target string) {
		// outside/existdir holds inner.db.
		dir := "existdir"
		if target != "exist" {
			dir = "missing.db"
		}
		link(t, "../../outside/"+dir, filepath.Join(e.root, "p"))
	}},
	{"chain of 7", "s0", usersDB("s0"), func(t *testing.T, e *rootEnv, target string) {
		// Within the link limit, so the walk reads every link and reaches
		// the last target.
		for i := range 6 {
			link(t, "s"+strconv.Itoa(i+1), filepath.Join(e.root, "s"+strconv.Itoa(i)))
		}
		link(t, "../../outside/"+outsideName(target), filepath.Join(e.root, "s6"))
	}},
	{"chain", "c0", usersDB("c0"), func(t *testing.T, e *rootEnv, target string) {
		for i := range 9 {
			link(t, "c"+strconv.Itoa(i+1), filepath.Join(e.root, "c"+strconv.Itoa(i)))
		}
		link(t, "../../outside/"+outsideName(target), filepath.Join(e.root, "c9"))
	}},
}

// Every way a database or one of its files can lead out of the workspace
// directory gives one fixed error, byte for byte the same whether the
// outside target exists or not, at the first open and at pool growth,
// through the query and the schema tools. It names no path outside and
// carries no cause, and nothing outside is touched (the env's sentinels,
// tripwire and descriptor audit).
func TestRootRefusalTable(t *testing.T) {
	ctx := context.Background()
	readOpts := engine.QueryOpts{MaxRows: 10, ReadOnly: true, Timeout: 10 * time.Second}
	tools := map[string]func(c *conn) error{
		"query": func(c *conn) error {
			_, err := c.Query(ctx, "SELECT count(*) FROM users", readOpts)
			return err
		},
		"schema": func(c *conn) error {
			_, err := c.Introspect(ctx)
			return err
		},
	}

	// The database itself: its name, a directory above it, or a chain of
	// links.
	for _, k := range rootOutLinks {
		t.Run(k.kind, func(t *testing.T) {
			for _, target := range []string{"exist", "missing"} {
				e := newRootEnv(t, k.real)
				path := filepath.Join(e.root, k.name)
				pools := map[string]*conn{}
				for tool := range tools {
					c := e.mustOpen(t, path, engine.ModeRO, 2)
					hold, err := c.db.Conn(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer hold.Close()
					pools[tool] = c
				}
				top := strings.Split(k.name, "/")[0]
				rename(t, filepath.Join(e.root, top), filepath.Join(e.root, top+".moved"))
				k.plant(t, e, target)
				for tool, run := range tools {
					err := run(pools[tool])
					wantErr(t, target+": growth through the "+tool+" tool", err, outsideErr())
					e.noOutsidePath(t, target, err)
				}
				for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
					_, err := e.open(t, path, mode, 1)
					wantErr(t, target+": first open ("+string(mode)+")", err, outsideErr())
					e.noOutsidePath(t, target, err)
				}
			}
		})
	}

	// The database's journal, WAL and shared-memory files. The database is
	// reached through an in-root link that moves to a second directory
	// after the first connection, so a second connection opens these files
	// through the workspace directory instead of the directory held for the
	// first. Just before that open, the second directory becomes a link out
	// of the workspace directory.
	for _, side := range []struct {
		name string
		wal  bool
		// op and nth name the barrier: the nth op on at.
		op  rootvfs.Op
		at  string
		nth int
		// hot plants a journal for SQLite to find, so that a read opens it.
		hot bool
	}{
		{name: "journal", op: rootvfs.OpOpenParent, at: "b", nth: 2, hot: true},
		{name: "wal", wal: true, op: rootvfs.OpOpenParent, at: "b", nth: 2},
		{name: "shm", wal: true, op: rootvfs.OpShmOpen, at: "b/shop.db-shm", nth: 1},
	} {
		for tool, run := range tools {
			t.Run(side.name+"/"+tool, func(t *testing.T) {
				for _, target := range []string{"exist", "missing"} {
					var b, lnk string
					e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
						b, lnk = filepath.Join(e.root, "b"), filepath.Join(e.root, "link")
						for _, d := range []string{"a", "b"} {
							db := testutil.SQLiteFixtureIn(t, filepath.Join(e.root, d))
							if side.wal {
								nativeExec(t, db, "PRAGMA journal_mode=WAL")
							}
						}
						if side.hot {
							if err := os.WriteFile(filepath.Join(b, "shop.db-journal"), []byte("not a journal"), 0o644); err != nil {
								t.Fatal(err)
							}
						}
						link(t, "a", lnk)
					})
					c := e.mustOpen(t, filepath.Join(lnk, "shop.db"), engine.ModeRO, 2)
					hold, err := c.db.Conn(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(lnk); err != nil {
						t.Fatal(err)
					}
					link(t, "b", lnk)
					dir := "existdir"
					if target != "exist" {
						dir = "missing.db"
					}
					ran := barrier(t, side.op, side.at, side.nth, func() {
						rename(t, b, b+".moved")
						link(t, filepath.Join(e.out, dir), b)
					})
					err = run(c)
					rootvfs.SetTestHook(nil)
					hold.Close()
					if !ran.Load() {
						t.Fatalf("%s: the barrier was never reached", target)
					}
					wantErr(t, target, err, outsideErr())
					e.noOutsidePath(t, target, err)
				}
			})
		}
	}
}

// mkfifo creates a FIFO with a system call, so the test needs no mkfifo
// command (the release image has none); platforms without FIFOs fail.
var mkfifo = func(string) error { return errors.New("no FIFOs on this platform") }

// fileKind plants a file of a kind other than a regular file with one link.
type fileKind struct {
	name  string
	plant func(t *testing.T, path string)
}

var fileKinds = []fileKind{
	{"fifo", func(t *testing.T, path string) {
		if err := mkfifo(path); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
	}},
	{"socket", func(t *testing.T, path string) {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		l.Close()
	}},
	{"directory", func(t *testing.T, path string) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}},
	{"two links", func(t *testing.T, path string) {
		if err := os.WriteFile(path+".link", []byte("SQLite format 3\x00"+string(make([]byte, 4080))), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(path+".link", path); err != nil {
			t.Fatal(err)
		}
	}},
}

// Each file kind other than a regular file with one link, as the database
// and as each of its files, gives the fixed file-kind error at the open and
// in a query, in both modes, and never blocks.
func TestRootKinds(t *testing.T) {
	const guard = 15 * time.Second
	ctx := context.Background()
	query := func(c *conn) error {
		_, err := c.Query(ctx, "SELECT count(*) FROM users", engine.QueryOpts{MaxRows: 10, ReadOnly: true, Timeout: 10 * time.Second})
		return err
	}
	for _, k := range fileKinds {
		for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
			for _, mode := range []engine.Mode{engine.ModeRO, engine.ModeRW} {
				what := "db" + suffix
				t.Run(k.name+"/"+what+"/"+string(mode), func(t *testing.T) {
					// Socket names are limited to about 100 bytes.
					tmp := os.TempDir()
					if len(tmp) > 40 {
						tmp = "/tmp"
					}
					base, err := os.MkdirTemp(tmp, "qhr")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { os.RemoveAll(base) })
					wal := func(t *testing.T, e *rootEnv) {
						if suffix == "-shm" {
							nativeExec(t, e.db, "PRAGMA journal_mode=WAL")
						}
					}

					// Planted before the open.
					e := newRootEnvIn(t, base+"/open", func(t *testing.T, e *rootEnv) {
						wal(t, e)
						path := e.db + suffix
						if suffix == "" {
							rename(t, e.db, e.db+".moved")
						}
						k.plant(t, path)
					})
					withinTime(t, guard, "open", func() { _, err = e.open(t, e.db, mode, 1) })
					wantErr(t, "open", err, fileKindErr())

					// Planted under an open pool. The database is swapped
					// while one connection is held, so that the query opens
					// another. Its journal and WAL file are found by the
					// next read on the open connection. Its shared-memory
					// file is opened only by a new connection once no
					// connection has the database open.
					e = newRootEnvIn(t, base+"/query", wal)
					c := e.mustOpen(t, e.db, mode, 2)
					switch suffix {
					case "":
						hold, err := c.db.Conn(ctx)
						if err != nil {
							t.Fatal(err)
						}
						defer hold.Close()
						rename(t, e.db, e.db+".moved")
					case "-shm":
						c.db.SetMaxIdleConns(0)
						deadline := time.Now().Add(15 * time.Second)
						for c.db.Stats().OpenConnections != 0 {
							if time.Now().After(deadline) {
								t.Fatal("the idle connection did not close")
							}
							time.Sleep(time.Millisecond)
						}
						if err := os.Remove(e.db + "-shm"); err != nil && !os.IsNotExist(err) {
							t.Fatal(err)
						}
					}
					k.plant(t, e.db+suffix)
					withinTime(t, guard, "query", func() { err = query(c) })
					wantErr(t, "query", err, fileKindErr())
				})
			}
		}
	}
}

// On macOS, whose file system ignores case by default: a DSN in lower case
// reaches X.db, as natively. A workspace directory spelled in another case
// fails the lexical check. A link to the sibling workspace spelled in upper
// case is refused. A workspace directory under /var, a link to /private/var,
// opens under its resolved name.
func TestRootRefusalCaseAndPrefix(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS file-name rules")
	}
	e := newRootEnv(t, func(t *testing.T, e *rootEnv) {
		rename(t, e.db, filepath.Join(e.root, "X.db"))
		link(t, "../WSB/exist.db", filepath.Join(e.root, "l.db"))
	})
	c := e.mustOpen(t, filepath.Join(e.root, "x.db"), engine.ModeRO, 1)
	if n := scalar(t, c, "SELECT count(*) FROM users"); n != "3" {
		t.Errorf("users = %s", n)
	}
	resolved, err := filepath.EvalSymlinks(e.root)
	if err != nil {
		t.Fatal(err)
	}
	if want := sqliteuri.File(filepath.Join(resolved, "x.db"), "vfs="+c.gen.Name()); c.gen.DSN("") != want {
		t.Errorf("DSN = %s, want %s", c.gen.DSN(""), want)
	}
	if strings.HasPrefix(e.root, "/var/") && !strings.HasPrefix(resolved, "/private/var/") {
		t.Errorf("%s resolves to %s", e.root, resolved)
	}

	upper := filepath.Join(filepath.Dir(e.root), strings.ToUpper(filepath.Base(e.root)), "X.db")
	_, err = e.open(t, upper, engine.ModeRO, 1)
	wantErr(t, "workspace directory in upper case", err, outsideErr())
	_, err = e.open(t, filepath.Join(e.root, "l.db"), engine.ModeRO, 1)
	wantErr(t, "link to the sibling in upper case", err, outsideErr())
}
