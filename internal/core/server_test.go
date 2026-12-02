package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/libc"
	sqlitelib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/catalog"
	"github.com/anderson-0/qh/internal/engine"
	_ "github.com/anderson-0/qh/internal/engine/postgres"
	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs"
	"github.com/anderson-0/qh/internal/pool"
	"github.com/anderson-0/qh/internal/qerr"
	"github.com/anderson-0/qh/internal/secret"
	"github.com/anderson-0/qh/internal/store"
	"github.com/anderson-0/qh/internal/testutil"
)

func newServiceWith(t *testing.T, st *store.SQLite, opts Options) *Service {
	t.Helper()
	key := make([]byte, secret.KeySize)
	rand.Read(key)
	keys, err := secret.NewKeyring(key)
	if err != nil {
		t.Fatal(err)
	}
	pools := pool.New(OpenConn, pool.Options{})
	t.Cleanup(pools.Close)
	svc := New(st, keys, pools, catalog.New(10*time.Minute), opts)
	t.Cleanup(svc.Close) // writes the queued query-log entries before the store closes
	return svc
}

func openStore(t *testing.T) *store.SQLite {
	t.Helper()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "qh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestSQLiteDisabled(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	db := testutil.SQLiteFixture(t)
	open := newServiceWith(t, st, Options{})
	if _, _, err := open.CreateConnection(ctx, ws, ConnInput{Name: "shop", Engine: "sqlite", DSN: db}, true); err != nil {
		t.Fatal(err)
	}
	locked := newServiceWith(t, st, Options{SQLiteDisabled: true})
	_, _, err := locked.CreateConnection(ctx, ws, ConnInput{Name: "other", Engine: "sqlite", DSN: db}, false)
	if err == nil || !strings.HasPrefix(err.Error(), "error[invalid]: SQLite connections are disabled on this server") {
		t.Fatalf("create: %v", err)
	}
	if _, err := locked.Query(ctx, ws, QueryInput{Source: "shop", Query: "SELECT 1"}); err == nil || qerr.From(err).Category != qerr.Invalid {
		t.Fatalf("existing sqlite connection still usable: %v", err)
	}
	if _, err := locked.TestInput(ctx, ws, ConnInput{Engine: "sqlite", DSN: db}); err == nil {
		t.Fatal("TestInput allowed sqlite")
	}
}

// copyFixture copies the SQLite fixture to dir/name.
func copyFixture(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(testutil.SQLiteFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The fixed errors for SQLite files a workspace may not open. They name no
// path and carry no cause.
const (
	sqliteOutside = "error[invalid]: sqlite path is outside the allowed directory. This server only opens SQLite files under its --sqlite-root"
	sqliteKind    = "error[invalid]: sqlite path is not a regular file with a single link. This server only opens regular SQLite files under its --sqlite-root"
)

// needSQLiteRoot skips t where server-mode SQLite files are refused.
func needSQLiteRoot(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("server-mode SQLite files are refused on " + runtime.GOOS)
	}
}

// wantFixed fails t unless err is exactly the fixed error want, in the
// invalid category, with no wrapped cause.
func wantFixed(t *testing.T, what string, err error, want string) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s: no error, want %q", what, want)
	case err.Error() != want:
		t.Errorf("%s: %q, want %q", what, err, want)
	case qerr.From(err).Category != qerr.Invalid:
		t.Errorf("%s: category %s", what, qerr.From(err).Category)
	case errors.Unwrap(err) != nil:
		t.Errorf("%s: wraps %v", what, errors.Unwrap(err))
	}
}

// refusedEverywhere checks that workspace w gets the fixed error want for
// dsn when it creates a connection with a test, tests the input, and queries
// a stored connection (stored without a test) named name.
func refusedEverywhere(t *testing.T, svc *Service, w, name, dsn, want string) {
	t.Helper()
	ctx := context.Background()
	_, _, err := svc.CreateConnection(ctx, w, ConnInput{Name: name, Engine: "sqlite", DSN: dsn}, true)
	wantFixed(t, w+": create "+dsn, err, want)
	_, err = svc.TestInput(ctx, w, ConnInput{Engine: "sqlite", DSN: dsn})
	wantFixed(t, w+": test input "+dsn, err, want)
	if _, _, err := svc.CreateConnection(ctx, w, ConnInput{Name: name, Engine: "sqlite", DSN: dsn, Mode: engine.ModeRW}, false); err != nil {
		t.Fatalf("%s: store %s: %v", w, dsn, err)
	}
	_, err = svc.Query(ctx, w, QueryInput{Source: name, Query: "SELECT count(*) FROM users"})
	wantFixed(t, w+": query "+dsn, err, want)
}

// dirContents returns the names and contents of the files in dir.
func dirContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

// scalarQuery runs q on source in workspace w and returns its only value.
func scalarQuery(t *testing.T, svc *Service, w, source, q string) string {
	t.Helper()
	r, err := svc.QueryResult(context.Background(), w, QueryInput{Source: source, Query: q})
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
		t.Fatalf("%s: %+v", q, r)
	}
	return r.Rows[0][0].Text
}

// liveVFS returns the names of the root VFSes SQLite has registered, one
// per open pool generation.
func liveVFS(t *testing.T) map[string]bool {
	t.Helper()
	tls := libc.NewTLS()
	defer tls.Close()
	const limit = 1 << 12 // far more generations than this package opens
	live := map[string]bool{}
	for n := 1; n <= limit; n++ {
		name := "qhroot-" + strconv.Itoa(n)
		z, err := libc.CString(name)
		if err != nil {
			t.Fatal(err)
		}
		if sqlitelib.Xsqlite3_vfs_find(tls, z) != 0 {
			if n > limit-64 {
				t.Fatalf("%s is near the scan limit; raise it", name)
			}
			live[name] = true
		}
		libc.Xfree(tls, z)
	}
	return live
}

// newVFS returns the names in live that are not in before.
func newVFS(before, live map[string]bool) []string {
	var out []string
	for name := range live {
		if !before[name] {
			out = append(out, name)
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		x, _ := strconv.Atoi(strings.TrimPrefix(a, "qhroot-"))
		y, _ := strconv.Atoi(strings.TrimPrefix(b, "qhroot-"))
		return x - y
	})
	return out
}

// waitVFS waits until the root VFSes registered since before are exactly
// want, and fails t after 15 seconds.
func waitVFS(t *testing.T, before map[string]bool, want ...string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := newVFS(before, liveVFS(t))
		if slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("registered VFSes %v, want %v", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Each workspace is confined to its own directory under the SQLite root.
func TestSQLiteRoot(t *testing.T) {
	needSQLiteRoot(t)
	ctx := context.Background()
	root := t.TempDir()
	mine := copyFixture(t, filepath.Join(root, ws), "a.db")
	theirs := copyFixture(t, filepath.Join(root, "team"), "b.db")
	shared := copyFixture(t, root, "c.db")
	outside := testutil.SQLiteFixture(t)
	svc := newServiceWith(t, openStore(t), Options{SQLiteRoot: root})
	if _, err := svc.CreateWorkspace(ctx, "team"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: "in", Engine: "sqlite", DSN: mine}, true); err != nil {
		t.Fatalf("inside: %v", err)
	}
	if _, err := svc.TestInput(ctx, ws, ConnInput{Engine: "sqlite", DSN: mine}); err != nil {
		t.Fatalf("test input inside: %v", err)
	}
	if _, _, err := svc.CreateConnection(ctx, "team", ConnInput{Name: "in", Engine: "sqlite", DSN: theirs}, true); err != nil {
		t.Fatalf("team inside: %v", err)
	}
	for _, dsn := range []string{theirs, shared, outside} {
		if _, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: "out", Engine: "sqlite", DSN: dsn}, true); err == nil || !strings.Contains(err.Error(), "outside the allowed directory") {
			t.Errorf("create %s: %v", dsn, err)
		}
		if _, err := svc.TestInput(ctx, ws, ConnInput{Engine: "sqlite", DSN: dsn}); err == nil || !strings.Contains(err.Error(), "outside the allowed directory") {
			t.Errorf("test input %s: %v", dsn, err)
		}
	}
	// A row that points into another workspace's directory (stored without
	// a test) is refused when it is used.
	if _, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: "sneaky", Engine: "sqlite", DSN: theirs}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Query(ctx, ws, QueryInput{Source: "sneaky", Query: "SELECT 1"}); err == nil || !strings.Contains(err.Error(), "outside the allowed directory") {
		t.Errorf("query sneaky: %v", err)
	}

	// A workspace whose name is a prefix of another's reaches neither
	// directory of the other.
	for _, name := range []string{"a", "ab"} {
		if _, err := svc.CreateWorkspace(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	inA := copyFixture(t, filepath.Join(root, "a"), "x.db")
	inAB := copyFixture(t, filepath.Join(root, "ab"), "x.db")
	if _, _, err := svc.CreateConnection(ctx, "a", ConnInput{Name: "in", Engine: "sqlite", DSN: inA}, true); err != nil {
		t.Fatalf("a inside: %v", err)
	}
	if _, _, err := svc.CreateConnection(ctx, "ab", ConnInput{Name: "in", Engine: "sqlite", DSN: inAB}, true); err != nil {
		t.Fatalf("ab inside: %v", err)
	}
	refusedEverywhere(t, svc, "a", "ab", inAB, sqliteOutside)
	refusedEverywhere(t, svc, "a", "ab-dots", filepath.Join(root, "a", "..", "ab", "x.db"), sqliteOutside)
	refusedEverywhere(t, svc, "ab", "a", inA, sqliteOutside)

	// Links from this workspace into the sibling's directory, and the
	// workspace directory itself as the database.
	mineDir := filepath.Dir(mine)
	if err := os.Symlink(filepath.Join("..", "team", "b.db"), filepath.Join(mineDir, "rel.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(theirs, filepath.Join(mineDir, "abs.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(copyFixture(t, filepath.Join(root, "team"), "h.db"), filepath.Join(mineDir, "hard.db")); err != nil {
		t.Fatal(err)
	}
	// The same links to files the sibling does not have, and a link to the
	// sibling's directory, get the same error.
	if err := os.Symlink(filepath.Join("..", "team", "none.db"), filepath.Join(mineDir, "rel-none.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "team", "none.db"), filepath.Join(mineDir, "abs-none.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "team"), filepath.Join(mineDir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	teamBefore := dirContents(t, filepath.Join(root, "team"))
	refusedEverywhere(t, svc, ws, "rel", filepath.Join(mineDir, "rel.db"), sqliteOutside)
	refusedEverywhere(t, svc, ws, "abs", filepath.Join(mineDir, "abs.db"), sqliteOutside)
	refusedEverywhere(t, svc, ws, "rel-none", filepath.Join(mineDir, "rel-none.db"), sqliteOutside)
	refusedEverywhere(t, svc, ws, "abs-none", filepath.Join(mineDir, "abs-none.db"), sqliteOutside)
	refusedEverywhere(t, svc, ws, "dirlink", filepath.Join(mineDir, "dirlink", "b.db"), sqliteOutside)
	refusedEverywhere(t, svc, ws, "dirlink-none", filepath.Join(mineDir, "dirlink", "none.db"), sqliteOutside)
	refusedEverywhere(t, svc, ws, "hard", filepath.Join(mineDir, "hard.db"), sqliteKind)
	refusedEverywhere(t, svc, ws, "dir", mineDir, sqliteOutside)
	refusedEverywhere(t, svc, ws, "dir-slash", mineDir+string(filepath.Separator), sqliteOutside)
	if teamAfter := dirContents(t, filepath.Join(root, "team")); !maps.Equal(teamBefore, teamAfter) {
		t.Errorf("the sibling's directory changed: %d entries before, %d after", len(teamBefore), len(teamAfter))
	}

	// The sibling still opens its own databases.
	if _, err := svc.Query(ctx, "team", QueryInput{Source: "in", Query: "SELECT count(*) FROM users"}); err != nil {
		t.Errorf("team query: %v", err)
	}
}

// A journal, WAL or shared-memory file of this workspace's database that
// links into the sibling's directory never reaches the sibling's file,
// whether the link's target exists or not. As natively, a link where SQLite
// creates or opens the file fails the statement that needs it, and a link
// that SQLite only looks for counts as absent. No error names the sibling,
// and its directory is unchanged.
func TestSQLiteRootSidecarIntoSibling(t *testing.T) {
	needSQLiteRoot(t)
	ctx := context.Background()
	const (
		cantOpen = "error[query_error]: unable to open database file"
		cantRead = "error[connection_failed]: cannot read database: unable to open database file"
	)
	for _, c := range []struct {
		name, suffix string
		wal          bool
		// The outcomes of a test, a read and a write; "" is success.
		create, read, write string
	}{
		{"rollback journal", "-journal", false, "", "", cantOpen},
		{"rollback wal", "-wal", false, "", "", ""},
		{"wal wal", "-wal", true, cantRead, cantRead, cantRead},
		{"wal shm", "-shm", true, cantRead, cantRead, cantRead},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, target := range []string{"victim.db", "missing.db"} {
				root := t.TempDir()
				db := copyFixture(t, filepath.Join(root, ws), "side.db")
				if c.wal {
					nativeWAL(t, db)
				}
				team := filepath.Join(root, "team")
				victim := copyFixture(t, team, "victim.db")
				want, err := os.ReadFile(victim)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join("..", "team", target), db+c.suffix); err != nil {
					t.Fatal(err)
				}
				svc := newServiceWith(t, openStore(t), Options{SQLiteRoot: root})
				_, _, cerr := svc.CreateConnection(ctx, ws, ConnInput{Name: "side", Engine: "sqlite", DSN: db, Mode: engine.ModeRW}, true)
				if cerr != nil {
					if _, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: "side", Engine: "sqlite", DSN: db, Mode: engine.ModeRW}, false); err != nil {
						t.Fatal(err)
					}
				}
				_, rerr := svc.Query(ctx, ws, QueryInput{Source: "side", Query: "SELECT count(*) FROM users"})
				_, werr := svc.Query(ctx, ws, QueryInput{Source: "side", Query: "INSERT INTO users (id, email) VALUES (900, 'side@example.com')"})
				for _, o := range []struct {
					what string
					err  error
					want string
				}{{"create", cerr, c.create}, {"read", rerr, c.read}, {"write", werr, c.write}} {
					got := ""
					if o.err != nil {
						got = o.err.Error()
					}
					if got != o.want {
						t.Errorf("%s, link to %s: %q, want %q", o.what, target, got, o.want)
					}
				}
				if got, err := os.ReadFile(victim); err != nil || !bytes.Equal(got, want) {
					t.Errorf("link to %s: the sibling's database changed: %v", target, err)
				}
				if entries, err := os.ReadDir(team); err != nil || len(entries) != 1 {
					t.Errorf("link to %s: the sibling's directory changed: %v %v", target, entries, err)
				}
			}
		})
	}
}

// nativeWAL switches the database at path to WAL mode with the default VFS.
// Its -wal and -shm files are gone once it closes.
func nativeWAL(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode %q: %v", mode, err)
	}
}

// A connection whose settings change while a query on its pool is still
// running: the query finishes on the retired generation, the next one opens
// a generation of its own, and the retired generation's VFS goes away once
// that query releases it.
func TestSQLiteRootGenerations(t *testing.T) {
	needSQLiteRoot(t)
	ctx := context.Background()
	root := t.TempDir()
	db := copyFixture(t, filepath.Join(root, ws), "gen.db")
	svc := newServiceWith(t, openStore(t), Options{SQLiteRoot: root})
	before := liveVFS(t)
	if _, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: "w", Engine: "sqlite", DSN: db, Mode: engine.ModeRW}, true); err != nil {
		t.Fatal(err)
	}
	waitVFS(t, before) // the test's generation is gone
	if _, err := svc.Query(ctx, ws, QueryInput{Source: "w", Query: "SELECT count(*) FROM users"}); err != nil {
		t.Fatal(err)
	}
	first := newVFS(before, liveVFS(t))
	if len(first) != 1 {
		t.Fatalf("after the first query: %v", first)
	}

	// The write stops just before it creates its journal, holding its
	// connection and the pool generation.
	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	rootvfs.SetTestHook(func(op rootvfs.Op, name string) {
		if op == rootvfs.OpOpenFile && strings.HasSuffix(name, "-journal") {
			once.Do(func() {
				close(reached)
				select {
				case <-release:
				case <-time.After(15 * time.Second):
				}
			})
		}
	})
	defer rootvfs.SetTestHook(nil)
	wrote := make(chan error, 1)
	go func() {
		_, err := svc.Query(ctx, ws, QueryInput{Source: "w", Query: "INSERT INTO users (id, email) VALUES (901, 'gen@example.com')"})
		wrote <- err
	}()
	select {
	case <-reached:
	case <-time.After(15 * time.Second):
		t.Fatal("the write never opened its journal")
	}

	desc := "changed"
	if _, _, err := svc.UpdateConnection(ctx, ws, "w", ConnPatch{Description: &desc}, false); err != nil {
		t.Fatal(err)
	}
	if n := scalarQuery(t, svc, ws, "w", "SELECT count(*) FROM users WHERE id = 901"); n != "0" {
		t.Fatalf("query on the new generation: %s rows", n)
	}
	both := newVFS(before, liveVFS(t))
	if len(both) != 2 || both[0] != first[0] {
		t.Fatalf("while the write runs: %v, want %s and a new one", both, first[0])
	}
	select {
	case err := <-wrote:
		t.Fatalf("the write finished early: %v", err)
	default:
	}

	close(release)
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("write on the retired generation: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the write did not finish")
	}
	waitVFS(t, before, both[1])
	if n := scalarQuery(t, svc, ws, "w", "SELECT count(*) FROM users WHERE id = 901"); n != "1" {
		t.Fatalf("the write is not visible on the new generation: %s rows", n)
	}

	// Testing input opens a generation and closes it.
	if tr, err := svc.TestInput(ctx, ws, ConnInput{Engine: "sqlite", DSN: db}); err != nil || !strings.HasPrefix(tr.ServerVersion, "SQLite ") {
		t.Fatalf("test input: %+v %v", tr, err)
	}
	waitVFS(t, before, both[1])
}

// A workspace directory that is a link to another directory is refused
// with the fixed error, and the operator gets a warning that names the
// workspace directory and nothing a tenant chose.
func TestSQLiteRootLinkedWorkspace(t *testing.T) {
	needSQLiteRoot(t)
	ctx := context.Background()
	root := t.TempDir()
	db := copyFixture(t, filepath.Join(root, "real"), "shop.db")
	if err := os.Symlink("real", filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	svc := newServiceWith(t, openStore(t), Options{SQLiteRoot: root})
	if _, err := svc.CreateWorkspace(ctx, "linked"); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	dsn := filepath.Join(root, "linked", "shop.db")
	_, err := svc.TestInput(ctx, "linked", ConnInput{Engine: "sqlite", DSN: dsn})
	wantFixed(t, "test input", err, sqliteOutside)
	log := logged.String()
	var refused []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, `msg="refused a SQLite workspace`) {
			refused = append(refused, line)
		}
	}
	if len(refused) != 1 || !strings.HasSuffix(refused[0], " dir="+filepath.Join(root, "linked")) {
		t.Errorf("warning: %q", log)
	}
	if strings.Contains(log, "shop.db") || strings.Contains(log, filepath.Dir(db)+"\n") {
		t.Errorf("the warning names the database or the link's target: %q", log)
	}
}

// Without a SQLite root, files open as before: links are followed, hard
// links are fine, and no root VFS is involved.
func TestSQLiteRootLocalMode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := copyFixture(t, filepath.Join(dir, "data"), "shop.db")
	if err := os.Symlink(db, filepath.Join(dir, "link.db")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Link(db, filepath.Join(dir, "hard.db")); err != nil {
		t.Fatal(err)
	}
	svc := newServiceWith(t, openStore(t), Options{})
	var ops atomic.Int64
	rootvfs.SetTestHook(func(rootvfs.Op, string) { ops.Add(1) })
	defer rootvfs.SetTestHook(nil)
	before := liveVFS(t)
	for _, name := range []string{"data", "link", "hard"} {
		dsn := filepath.Join(dir, name+".db")
		if name == "data" {
			dsn = db
		}
		if _, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: name, Engine: "sqlite", DSN: dsn, Mode: engine.ModeRW}, true); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := svc.Query(ctx, ws, QueryInput{Source: name, Query: "SELECT count(*) FROM users"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := svc.Schema(ctx, ws, SchemaInput{Source: name}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := svc.Query(ctx, ws, QueryInput{Source: "link", Query: "INSERT INTO users (id, email) VALUES (902, 'local@example.com')"}); err != nil {
		t.Fatal(err)
	}
	if n := scalarQuery(t, svc, ws, "hard", "SELECT count(*) FROM users WHERE id = 902"); n != "1" {
		t.Fatalf("the write through the link is not visible through the hard link: %s rows", n)
	}
	if got := newVFS(before, liveVFS(t)); len(got) != 0 {
		t.Errorf("local mode registered %v", got)
	}
	if n := ops.Load(); n != 0 {
		t.Errorf("local mode made %d root VFS calls", n)
	}
}

func TestDialOption(t *testing.T) {
	ctx := context.Background()
	called := false
	svc := newServiceWith(t, openStore(t), Options{Dial: func(context.Context, string, string) (net.Conn, error) {
		called = true
		return nil, errors.New("refused by policy")
	}})
	_, _, err := svc.CreateConnection(ctx, ws, ConnInput{Name: "pg", Engine: "postgres", DSN: "postgres://u:hunter22@db.example.com/db?connect_timeout=2"}, true)
	if !called || err == nil || !strings.Contains(err.Error(), "refused by policy") || strings.Contains(err.Error(), "hunter22") {
		t.Fatalf("called=%v err=%v", called, err)
	}
}

func TestQueryResultCatalogAndTestInput(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.addShop(t, engine.ModeRO)
	r, err := h.svc.QueryResult(ctx, ws, QueryInput{Source: "shop", Query: "SELECT count(*) AS n FROM orders"})
	if err != nil || len(r.Columns) != 1 || r.Columns[0].Name != "n" || r.Rows[0][0].Text != "250" {
		t.Fatalf("query result: %+v %v", r, err)
	}
	cat, err := h.svc.Catalog(ctx, ws, "shop")
	if err != nil || len(cat.Lookup("users")) != 1 {
		t.Fatalf("catalog: %v", err)
	}
	tr, err := h.svc.TestInput(ctx, ws, ConnInput{Engine: "sqlite", DSN: testutil.SQLiteFixture(t)})
	if err != nil || !strings.HasPrefix(tr.ServerVersion, "SQLite ") {
		t.Fatalf("test input: %+v %v", tr, err)
	}
	if _, err := h.svc.TestInput(ctx, ws, ConnInput{Engine: "sqlite", DSN: filepath.Join(t.TempDir(), "missing.db")}); qerr.From(err).Category != qerr.ConnectionFailed {
		t.Fatalf("missing file: %v", err)
	}
}

func TestWorkspaceOperations(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if _, err := h.svc.CreateWorkspace(ctx, "team"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"team":  `error[invalid]: a workspace named "team" already exists`,
		"Team!": `error[invalid]: invalid workspace name "Team!"`,
		"":      `error[invalid]: invalid workspace name ""`,
	} {
		if _, err := h.svc.CreateWorkspace(ctx, name); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: %v", name, err)
		}
	}
	list, err := h.svc.ListWorkspaces(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "default" || list[1].Name != "team" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, _, err := h.svc.CreateConnection(ctx, "team", ConnInput{Name: "shop", Engine: "sqlite", DSN: testutil.SQLiteFixture(t)}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Query(ctx, "team", QueryInput{Source: "shop", Query: "SELECT 1"}); err != nil {
		t.Fatal(err) // opens a pool for the connection
	}
	if ok, _ := h.svc.WorkspaceExists(ctx, "team"); !ok {
		t.Fatal("team should exist")
	}
	if err := h.svc.DeleteWorkspace(ctx, "default"); err == nil || !strings.HasPrefix(err.Error(), "error[invalid]: the default workspace cannot be deleted") {
		t.Fatalf("delete default: %v", err)
	}
	if err := h.svc.DeleteWorkspace(ctx, "team"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := h.svc.WorkspaceExists(ctx, "team"); ok {
		t.Fatal("team still exists")
	}
	if err := h.svc.DeleteWorkspace(ctx, "team"); err == nil || !strings.HasPrefix(err.Error(), `error[unknown_source]: no workspace named "team"`) {
		t.Fatalf("delete twice: %v", err)
	}
	if _, err := h.svc.Query(ctx, "team", QueryInput{Source: "shop", Query: "SELECT 1"}); qerr.From(err).Category != qerr.UnknownSource {
		t.Fatalf("connection outlived its workspace: %v", err)
	}
}

func TestServerDSNGate(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	key := make([]byte, secret.KeySize)
	rand.Read(key)
	keys, err := secret.NewKeyring(key)
	if err != nil {
		t.Fatal(err)
	}
	pools := pool.New(OpenConn, pool.Options{})
	t.Cleanup(pools.Close)
	bad := "postgres://u:hunter22@db.example.com/db?connect_timeout=2&passfile=/etc/hosts"
	// A row stored before the gate existed (or by local mode on the same store).
	local := New(st, keys, pools, catalog.New(10*time.Minute))
	t.Cleanup(local.Close)
	if _, _, err := local.CreateConnection(ctx, ws, ConnInput{Name: "legacy", Engine: "postgres", DSN: bad}, false); err != nil {
		t.Fatal(err)
	}
	dialed := false
	server := New(st, keys, pools, catalog.New(10*time.Minute), Options{Dial: func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("refused by policy")
	}})
	t.Cleanup(server.Close)
	const want = "error[invalid]: this server only accepts these Postgres connection settings"
	check := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), want) || strings.Contains(err.Error(), "hunter22") || strings.Contains(err.Error(), "/etc/hosts") {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, _, err = server.CreateConnection(ctx, ws, ConnInput{Name: "new", Engine: "postgres", DSN: bad}, false)
	check("create", err)
	_, err = server.TestInput(ctx, ws, ConnInput{Engine: "postgres", DSN: bad})
	check("test input", err)
	desc := "changed"
	_, _, err = server.UpdateConnection(ctx, ws, "legacy", ConnPatch{Description: &desc}, false)
	check("update", err)
	_, err = server.Query(ctx, ws, QueryInput{Source: "legacy", Query: "SELECT 1"})
	check("query (resolve)", err)
	_, err = server.TestConnection(ctx, ws, "legacy")
	check("test connection (resolve)", err)
	info, err := server.GetConnection(ctx, ws, "legacy")
	if err != nil || strings.Contains(info.DSN, "passfile") || strings.Contains(info.DSN, "db.example.com") || !strings.HasPrefix(info.DSN, "<") {
		t.Errorf("info: %+v %v", info, err)
	}
	if dialed {
		t.Error("dialed despite a refused setting")
	}
	if _, _, err := server.CreateConnection(ctx, ws, ConnInput{Name: "ok", Engine: "postgres", DSN: "postgres://u:hunter22@db.example.com/db"}, false); err != nil {
		t.Errorf("allowed DSN refused: %v", err)
	}
}
