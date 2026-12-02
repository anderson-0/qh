package rootvfs

import (
	"context"
	"database/sql/driver"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	msqlite "modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/sqliteuri"
)

// Config describes one pool generation's database under a workspace
// directory.
type Config struct {
	Root     string // the workspace directory (engine.ConnSpec.FileRoot)
	Path     string // absolute database path, lexically inside Root
	ReadOnly bool
}

var (
	ErrNoDir       = errors.New("rootvfs: workspace directory missing or not a directory")
	ErrNotPlainDir = errors.New("rootvfs: workspace directory is not a plain directory")
	ErrUnsupported = errors.New("rootvfs: unsupported platform")

	errClosing = errors.New("rootvfs: the database is closing")
)

// platformErr, when set, is what Open returns on this platform.
var platformErr error

var (
	// teardownWait is how long Close waits in the background for opens in
	// progress and open files before it gives up and leaks the generation.
	teardownWait = 10 * time.Second
	// teardownPoll is how often the background teardown checks.
	teardownPoll = 200 * time.Microsecond
)

// vfsSeq numbers the registered VFS names.
var vfsSeq atomic.Uint64

// Gen is one pool generation: a held workspace root and the VFS registered
// for it.
type Gen struct {
	name     string  // qhroot-<n>
	handle   uintptr // key in gens, and pAppData of the VFS
	dir      string  // the workspace directory, cleaned, for operator warnings
	root     *os.Root
	m        mapping
	mainRel  string // the database's root-relative path, "" if the mapping refuses it
	mainName string // the database's logical name, which the DSN carries
	readOnly bool

	vfs   uintptr // sqlite3_vfs in libc memory, 0 once unregistered
	zName uintptr // its name in libc memory

	inflight  atomic.Int64 // Connect calls in progress
	openFiles atomic.Int64 // VFS files open
	closing   atomic.Bool
	closed    chan struct{}

	mainsMu   sync.Mutex
	mains     map[string]struct{} // main-file names xOpen accepts
	mainOrder []string            // the same names, oldest first

	parentMu  sync.Mutex                // serializes the first open of the held parent
	parent    atomic.Pointer[heldDir]   // the held parent, nil until the first main open
	walkOnly  bool                      // never hold a parent; set only by TestCostReport, before first use
	mainAttrs atomic.Pointer[mainAttrs] // the database's attributes at its last open

	kindRefusals atomic.Uint64 // opens refused for the kind of file
}

// heldDir is a generation's held parent: the directory of its database,
// opened through the root at the first main-file open and closed at
// teardown.
type heldDir struct {
	dir string   // root-relative, "." for the workspace directory itself
	f   *os.File // owns fd
	fd  int
}

// mainAttrs are the database file's permission bits and owner, which new
// journal and WAL files take, as natively.
type mainAttrs struct {
	perm     uint32
	uid, gid uint32
}

// Open opens cfg.Root, checks it and registers a VFS for one generation.
//
// A missing root, or one that is not a directory, returns ErrNoDir. A root
// that is a symlink (or another reparse point), or whose identity differs
// from the directory just opened, returns ErrNotPlainDir and logs a warning
// that names the workspace directory.
func Open(cfg Config) (*Gen, error) {
	if platformErr != nil {
		return nil, platformErr
	}
	dir := filepath.Clean(cfg.Root)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrNoDir
	}
	if !plainDir(root, dir) {
		root.Close()
		slog.Default().Warn("refused a SQLite workspace directory that is not a plain directory; it must be a directory, not a link to one", "dir", dir)
		return nil, ErrNotPlainDir
	}
	m, err := newMapping(dir)
	if err != nil {
		root.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNoDir
		}
		return nil, err
	}
	g := &Gen{
		name:     "qhroot-" + strconv.FormatUint(vfsSeq.Add(1), 10),
		dir:      dir,
		root:     root,
		m:        m,
		readOnly: cfg.ReadOnly,
		closed:   make(chan struct{}),
	}
	if rel, ok := m.rel(cfg.Path); ok {
		g.mainRel, g.mainName = rel, m.logical(rel)
	} else {
		// The VFS refuses this name when SQLite opens it.
		g.mainName = filepath.Clean(cfg.Path)
	}
	addGen(g)
	if err := register(g); err != nil {
		dropGen(g.handle)
		root.Close()
		return nil, err
	}
	return g, nil
}

// plainDir reports whether dir is a directory, not a symlink or other
// reparse point, with the identity of the opened root.
func plainDir(root *os.Root, dir string) bool {
	lfi, err := os.Lstat(dir)
	if err != nil || lfi.Mode().Type() != fs.ModeDir {
		return false
	}
	rfi, err := root.Stat(".")
	return err == nil && os.SameFile(lfi, rfi)
}

// FileKindRefusals counts the opens this generation has refused because the
// file was not a regular file with a single link. Each returned SQLITE_PERM.
// A lock that the operating system refuses with EPERM also returns
// SQLITE_PERM, as natively, but does not count here, so a caller that reads
// the count before and after an operation can tell the two apart.
func (g *Gen) FileKindRefusals() uint64 { return g.kindRefusals.Load() }

// kindRC counts rc as a file-kind refusal when it is SQLITE_PERM, and
// returns it.
func (g *Gen) kindRC(rc int32) int32 {
	if rc == lib.SQLITE_PERM {
		g.kindRefusals.Add(1)
	}
	return rc
}

// Name returns the registered VFS name, qhroot-<n>.
func (g *Gen) Name() string { return g.name }

// DSN returns the file: URI for the database (sqliteuri.File of its logical
// name), with vfs=<name> before query, an encoded query string.
func (g *Gen) DSN(query string) string {
	q := "vfs=" + g.name
	if query != "" {
		q += "&" + query
	}
	return sqliteuri.File(g.mainName, q)
}

// Connector returns a driver.Connector over msqlite.NewConnector(dsn) that
// counts Connect calls in progress and refuses new ones once Close starts.
func (g *Gen) Connector(dsn string) (driver.Connector, error) {
	inner, err := msqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return &connector{g: g, inner: inner}, nil
}

// connector counts the Connect calls in progress. It does not wrap the driver
// connections it returns: the driver's attach limit needs its own connection
// type, and a live connection always holds its main file open through the
// VFS, so the open-file count covers it.
type connector struct {
	g     *Gen
	inner driver.Connector
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	g := c.g
	// Count first, then check closing; Close sets closing first, then reads
	// the count. One of the two always sees the other.
	g.inflight.Add(1)
	defer g.inflight.Add(-1)
	if g.closing.Load() {
		return nil, errClosing
	}
	testHook(OpConnect, g.mainRel)
	return c.inner.Connect(ctx)
}

func (c *connector) Driver() driver.Driver { return c.inner.Driver() }

// Close refuses new opens. Once opens in progress and open files reach zero,
// it unregisters the VFS, frees its memory, closes the held parent and closes
// the root, in a goroutine if it has to wait. If they do not reach zero
// within teardownWait, it logs a warning and leaks the VFS and the root
// rather than free them while SQLite may still call in. Call it after
// sql.DB.Close. Safe to call twice.
func (g *Gen) Close() error {
	if !g.closing.CompareAndSwap(false, true) {
		return nil
	}
	if g.idle() {
		g.teardown()
		return nil
	}
	go g.teardownWhenIdle()
	return nil
}

// Closed is closed when teardown has finished or given up. Tests only.
func (g *Gen) Closed() <-chan struct{} { return g.closed }

// idle reports whether no Connect is in progress and no VFS file is open.
// Teardown starts as soon as it is true, so ioClose must call dropFile only
// after it is done with the file and the generation.
func (g *Gen) idle() bool {
	return g.inflight.Load() == 0 && g.openFiles.Load() == 0
}

func (g *Gen) teardownWhenIdle() {
	deadline := time.Now().Add(teardownWait)
	for !g.idle() {
		if time.Now().After(deadline) {
			slog.Default().Warn("a SQLite workspace directory was still in use after its database closed; keeping its directory handle open", "dir", g.dir, "waited", teardownWait)
			close(g.closed)
			return
		}
		time.Sleep(teardownPoll)
	}
	g.teardown()
}

// teardown unregisters the VFS, frees its memory, closes the held parent and
// closes the root.
func (g *Gen) teardown() {
	unregister(g)
	dropGen(g.handle)
	if p := g.parent.Load(); p != nil {
		p.f.Close()
	}
	g.root.Close()
	close(g.closed)
}
