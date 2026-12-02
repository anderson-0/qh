//go:build linux || darwin || windows

package rootvfs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	msqlite "modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/sqliteuri"
)

// openGen opens a generation for a database name under a new workspace
// directory and closes it at the end of the test.
func openGen(t *testing.T, readOnly bool) (*Gen, string) {
	t.Helper()
	root := t.TempDir()
	g, err := Open(Config{Root: root, Path: filepath.Join(root, "x.db"), ReadOnly: readOnly})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { g.Close() })
	return g, root
}

// isClosed reports whether ch is closed, without waiting.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// waitClosed waits for ch, failing the test after 15 s.
func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(15 * time.Second):
		t.Fatal("teardown did not finish")
	}
}

// captureLog sends slog.Default to a buffer for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestGenRegisterUnregister(t *testing.T) {
	needPlatform(t)
	g, _ := openGen(t, false)
	p := findVFS(g.Name())
	if p == 0 {
		t.Fatalf("VFS %s is not registered", g.Name())
	}
	if got := genOf(p); got != g {
		t.Fatalf("pAppData resolves to %p, want %p", got, g)
	}
	if findVFS("") == p {
		t.Fatal("the generation's VFS became the default VFS")
	}

	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, g.Closed())
	if findVFS(g.Name()) != 0 {
		t.Fatalf("VFS %s is still registered after Close", g.Name())
	}
	if genByHandle(g.handle) != nil {
		t.Fatal("the generation's handle is still in use after Close")
	}
	if err := g.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestGenCloseWithNothingOpenFinishesAtOnce(t *testing.T) {
	needPlatform(t)
	g, _ := openGen(t, true)
	g.Close()
	if !isClosed(g.Closed()) {
		t.Fatal("Close returned before teardown finished, with nothing open")
	}
}

func TestGenNames(t *testing.T) {
	needPlatform(t)
	// The workspace and file names look like VFS names; the generated names
	// must not come from them.
	root := filepath.Join(t.TempDir(), "qhroot-7")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Root: root, Path: filepath.Join(root, "qhroot-8.db")}
	a, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	valid := regexp.MustCompile(`^qhroot-[0-9]+$`)
	for _, g := range []*Gen{a, b} {
		if !valid.MatchString(g.Name()) {
			t.Errorf("name %q does not have the form qhroot-<n>", g.Name())
		}
	}
	if a.Name() == b.Name() {
		t.Fatalf("two generations share the name %q", a.Name())
	}
	if findVFS(a.Name()) == findVFS(b.Name()) {
		t.Fatal("two generations share one VFS")
	}
}

func TestGenDSN(t *testing.T) {
	needPlatform(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	g, err := Open(Config{Root: root, Path: filepath.Join(root, "sub", "x.db"), ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	// The DSN carries the logical name: the workspace directory with its
	// symlinks resolved on Unix (macOS temp directories sit under /var, a
	// link to /private/var), and as given on Windows.
	prefix := root
	if filepath.Separator == '/' {
		if prefix, err = filepath.EvalSymlinks(root); err != nil {
			t.Fatal(err)
		}
	}
	logical := filepath.Join(prefix, "sub", "x.db")
	q := "mode=ro&_busy_timeout=5000&_query_only=1"
	if got, want := g.DSN(q), sqliteuri.File(logical, "vfs="+g.Name()+"&"+q); got != want {
		t.Errorf("DSN(%q) = %q, want %q", q, got, want)
	}
	if got, want := g.DSN(""), sqliteuri.File(logical, "vfs="+g.Name()); got != want {
		t.Errorf("DSN(\"\") = %q, want %q", got, want)
	}
}

func TestGenMissingOrFileRoot(t *testing.T) {
	needPlatform(t)
	dir := t.TempDir()
	notDir := filepath.Join(dir, "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{filepath.Join(dir, "missing"), notDir} {
		before := len(gensSnapshot())
		g, err := Open(Config{Root: root, Path: filepath.Join(root, "x.db")})
		if !errors.Is(err, ErrNoDir) {
			if g != nil {
				g.Close()
			}
			t.Errorf("Open(root %s) = %v, want ErrNoDir", filepath.Base(root), err)
		}
		if after := len(gensSnapshot()); after != before {
			t.Errorf("Open(root %s) left %d generations registered", filepath.Base(root), after-before)
		}
	}
}

func TestGenSymlinkedRoot(t *testing.T) {
	needPlatform(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ws")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	for _, root := range []string{link, link + string(filepath.Separator)} {
		buf := captureLog(t)
		g, err := Open(Config{Root: root, Path: filepath.Join(link, "tenant-file.db")})
		if !errors.Is(err, ErrNotPlainDir) {
			if g != nil {
				g.Close()
			}
			t.Fatalf("Open(%q) = %v, want ErrNotPlainDir", root, err)
		}
		out := buf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, link) {
			t.Errorf("warning %q does not name the workspace directory", out)
		}
		if strings.Contains(out, "tenant-file") {
			t.Errorf("warning %q names the database", out)
		}
	}
}

func TestGenConnectFailsCleanly(t *testing.T) {
	needPlatform(t)
	g, _ := openGen(t, false)
	var (
		mu       sync.Mutex
		connects []string
	)
	SetTestHook(func(op Op, name string) {
		if op == OpConnect {
			mu.Lock()
			connects = append(connects, name)
			mu.Unlock()
		}
	})
	defer SetTestHook(nil)

	cn, err := g.Connector(g.DSN("mode=rw&_busy_timeout=5000"))
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(cn)
	err = db.PingContext(context.Background())
	var se *msqlite.Error
	if !errors.As(err, &se) || se.Code()&0xff != lib.SQLITE_CANTOPEN {
		t.Fatalf("Ping of a missing database = %v, want SQLITE_CANTOPEN", err)
	}
	mu.Lock()
	if len(connects) == 0 || connects[0] != "x.db" {
		t.Errorf("hook saw connects %q, want x.db", connects)
	}
	mu.Unlock()
	if n := g.inflight.Load(); n != 0 {
		t.Errorf("%d connects still counted in progress", n)
	}
	db.Close()
	g.Close()
	if !isClosed(g.Closed()) {
		t.Fatal("teardown did not finish at Close after a failed connect")
	}
}

func TestGenConnectAfterClose(t *testing.T) {
	needPlatform(t)
	g, _ := openGen(t, false)
	cn, err := g.Connector(g.DSN("mode=rw&_busy_timeout=5000"))
	if err != nil {
		t.Fatal(err)
	}
	var connects int
	SetTestHook(func(op Op, name string) {
		if op == OpConnect {
			connects++
		}
	})
	defer SetTestHook(nil)

	g.Close()
	waitClosed(t, g.Closed())
	c, err := cn.Connect(context.Background())
	if !errors.Is(err, errClosing) {
		if c != nil {
			c.Close()
		}
		t.Fatalf("Connect after Close = %v, want errClosing", err)
	}
	if connects != 0 {
		t.Errorf("Connect after Close reached the driver %d times", connects)
	}
	if n := g.inflight.Load(); n != 0 {
		t.Errorf("%d connects still counted in progress", n)
	}
}

func TestGenCloseWaitsForOpenFiles(t *testing.T) {
	needPlatform(t)
	g, _ := openGen(t, false)
	h := addFile(&file{g: g})
	g.Close()
	if isClosed(g.Closed()) {
		t.Fatal("teardown finished while a file was open")
	}
	if findVFS(g.Name()) == 0 {
		t.Fatal("VFS unregistered while a file was open")
	}
	dropFile(h)
	waitClosed(t, g.Closed())
	if findVFS(g.Name()) != 0 {
		t.Fatal("VFS still registered after the last file closed")
	}
}

func TestGenCloseGivesUp(t *testing.T) {
	needPlatform(t)
	old := teardownWait
	teardownWait = 20 * time.Millisecond
	defer func() { teardownWait = old }()

	buf := captureLog(t)
	g, root := openGen(t, false)
	h := addFile(&file{g: g})
	g.Close()
	waitClosed(t, g.Closed())
	if findVFS(g.Name()) == 0 {
		t.Fatal("VFS unregistered while a file was still open")
	}
	if genByHandle(g.handle) != g {
		t.Fatal("generation handle dropped while a file was still open")
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, filepath.Clean(root)) {
		t.Errorf("warning %q does not name the workspace directory", out)
	}
	if strings.Contains(out, "x.db") {
		t.Errorf("warning %q names the database", out)
	}

	// Release what the leak kept, so later tests start clean.
	dropFile(h)
	unregister(g)
	dropGen(g.handle)
	g.root.Close()
}

// gensSnapshot returns the generations registered now.
func gensSnapshot() map[uintptr]*Gen {
	handleMu.RLock()
	defer handleMu.RUnlock()
	m := make(map[uintptr]*Gen, len(gens))
	for h, g := range gens {
		m[h] = g
	}
	return m
}
