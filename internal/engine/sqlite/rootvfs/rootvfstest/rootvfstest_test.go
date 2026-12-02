package rootvfstest

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/sqliteuri"
)

func TestMain(m *testing.M) {
	HelperMain()
	os.Exit(m.Run())
}

// openNative opens path with the default VFS and runs stmts.
func openNative(t *testing.T, path string, stmts ...string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteuri.File(path, "mode=rwc"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return db
}

// recorder is a testing.TB that records failures instead of failing.
type recorder struct {
	testing.TB
	failures []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func TestTripwireRecordsWatchedNames(t *testing.T) {
	watched := t.TempDir()
	other := t.TempDir()
	p, _ := loadDefault()
	want := methods{
		open:     fnptr[openFn](tripOpen),
		delete:   fnptr[deleteFn](tripDelete),
		access:   fnptr[accessFn](tripAccess),
		fullPath: fnptr[fullPathFn](tripFullPathname),
	}
	if got := load((*lib.Tsqlite3_vfs)(cptr(p))); got != want {
		t.Fatal("the default VFS does not carry the recording methods")
	}
	var tw *Tripwire
	t.Run("installed", func(t *testing.T) {
		tw = InstallTripwire(t, watched)
		openNative(t, filepath.Join(other, "other.db"), "CREATE TABLE t (x)").Close()
		if calls := tw.Calls(); len(calls) != 0 {
			t.Fatalf("calls for a directory that is not watched: %v", calls)
		}
		openNative(t, filepath.Join(watched, "x.db"), "CREATE TABLE t (x)", "INSERT INTO t VALUES (1)").Close()
		seen := map[string]bool{}
		for _, c := range tw.Calls() {
			if strings.EqualFold(filepath.Base(c.Name), "x.db") {
				seen[c.Method] = true
			}
		}
		for _, m := range []string{"xFullPathname", "xOpen"} {
			if !seen[m] {
				t.Errorf("no %s call recorded for x.db; calls: %v", m, tw.Calls())
			}
		}
		r := &recorder{TB: t}
		tw.Check(r)
		if len(r.failures) != 1 {
			t.Errorf("Check reported %d failures, want 1", len(r.failures))
		}
	})
	// The tripwire stops recording when its test ends.
	n := len(tw.Calls())
	openNative(t, filepath.Join(watched, "y.db"), "CREATE TABLE t (x)").Close()
	if got := len(tw.Calls()); got != n {
		t.Fatalf("%d calls recorded after the test ended", got-n)
	}
}

func TestTripwireConcurrentUse(t *testing.T) {
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()}
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 20 {
				db, err := sql.Open("sqlite", sqliteuri.File(filepath.Join(dir, fmt.Sprintf("%d.db", j)), "mode=rwc"))
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := db.Exec("CREATE TABLE t (x); INSERT INTO t VALUES (?)", i); err != nil {
					t.Error(err)
				}
				db.Close()
				NativeAccess(filepath.Join(dir, "missing.db"), lib.SQLITE_ACCESS_EXISTS)
				NativeFullPathname(filepath.Join(dir, "missing.db"))
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	// Register and unregister tripwires for as long as the opens run.
	for i := 0; ; i++ {
		select {
		case <-done:
			if i == 0 {
				t.Fatal("no tripwire registered while the opens ran")
			}
			return
		default:
		}
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			InstallTripwire(t, dirs[i%len(dirs)]).Calls()
		})
	}
}

func TestNativeMethods(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.db")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, rc := NativeAccess(path, lib.SQLITE_ACCESS_EXISTS); rc != lib.SQLITE_OK || res != 1 {
		t.Errorf("access existing = %d, %d; want 1, 0", res, rc)
	}
	full, rc := NativeFullPathname(path)
	if rc != lib.SQLITE_OK && rc != lib.SQLITE_OK_SYMLINK {
		t.Fatalf("full pathname rc = %d", rc)
	}
	if !strings.EqualFold(filepath.Base(full), "x.db") {
		t.Errorf("full pathname = %q", full)
	}
	if rc := NativeDelete(path, false); rc != lib.SQLITE_OK {
		t.Errorf("delete rc = %d", rc)
	}
	if res, rc := NativeAccess(path, lib.SQLITE_ACCESS_EXISTS); rc != lib.SQLITE_OK || res != 0 {
		t.Errorf("access deleted = %d, %d; want 0, 0", res, rc)
	}
	if rc := NativeDelete(path, false); rc != lib.SQLITE_IOERR_DELETE_NOENT {
		t.Errorf("delete missing rc = %d, want %d", rc, lib.SQLITE_IOERR_DELETE_NOENT)
	}
}

func TestSentinelsDetectChanges(t *testing.T) {
	cases := []struct {
		name   string
		change func(t *testing.T, s Site)
	}{
		{"none", func(*testing.T, Site) {}},
		{"content", func(t *testing.T, s Site) { write(t, s.Existing, "sentinel XXXXXXXX\n") }},
		{"created", func(t *testing.T, s Site) { write(t, s.Missing, "") }},
		{"removed", func(t *testing.T, s Site) {
			if err := os.RemoveAll(s.Directory); err != nil {
				t.Fatal(err)
			}
		}},
		{"inner", func(t *testing.T, s Site) { write(t, filepath.Join(s.Directory, "inner.db"), "x") }},
		{"touched", func(t *testing.T, s Site) {
			if err := os.Chtimes(s.Existing, time.Now(), time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sibling := filepath.Join(t.TempDir(), "wsB")
			outside := t.TempDir()
			s := PlantSentinels(t, sibling, outside)
			if len(s.Sites) != 2 {
				t.Fatalf("%d sites", len(s.Sites))
			}
			for _, site := range s.Sites {
				if _, err := os.Stat(site.Existing); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(site.Missing); !os.IsNotExist(err) {
					t.Fatalf("missing name: %v", err)
				}
				if fi, err := os.Stat(site.Directory); err != nil || !fi.IsDir() {
					t.Fatalf("directory: %v", err)
				}
			}
			c.change(t, s.Sites[1])
			r := &recorder{TB: t}
			s.Check(r)
			want := 1
			if c.name == "none" {
				want = 0
			}
			if len(r.failures) != want {
				t.Fatalf("Check reported %d failures, want %d: %v", len(r.failures), want, r.failures)
			}
			if want == 1 && !strings.Contains(r.failures[0], s.Sites[1].Dir) {
				t.Errorf("failure does not name the directory: %s", r.failures[0])
			}
		})
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHelperRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db := openNative(t, path, "CREATE TABLE t (id INTEGER PRIMARY KEY, v BLOB)")

	if lines := RunHelper(t, Script{Action: ActWrite, DB: path, Rows: 3}); len(lines) != 1 || lines[0] != "done 3" {
		t.Fatalf("write: %q", lines)
	}
	if n := count(t, db); n != 3 {
		t.Fatalf("rows after write = %d, want 3", n)
	}

	hold := StartHelper(t, Script{Action: ActHold, DB: path, Mode: "exclusive"})
	if line := hold.Line(t); line != "ready" {
		t.Fatalf("hold: %q", line)
	}
	if lines := RunHelper(t, Script{Action: ActProbe, DB: path, Ranges: MainLockRanges}); len(lines) != 1 || lines[0] != "locks W W W" {
		t.Errorf("probe under an exclusive lock: %q", lines)
	}
	if lines := RunHelper(t, Script{Action: ActWrite, DB: path, Rows: 1}); len(lines) != 1 || lines[0] != "rc 5" {
		t.Errorf("write under an exclusive lock: %q", lines)
	}
	hold.Release(t)
	if line := hold.Line(t); line != "done" {
		t.Fatalf("release: %q", line)
	}
	hold.Wait(t)
	if lines := RunHelper(t, Script{Action: ActProbe, DB: path, Ranges: MainLockRanges}); len(lines) != 1 || lines[0] != "locks - - -" {
		t.Errorf("probe after release: %q", lines)
	}

	crash := StartHelper(t, Script{Action: ActCrash, DB: path, Rows: 200})
	if line := crash.Line(t); line != "ready" {
		t.Fatalf("crash: %q", line)
	}
	crash.Kill()
	if fi, err := os.Stat(path + "-journal"); err != nil || fi.Size() == 0 {
		t.Errorf("no journal left by the killed helper: %v", err)
	}
	var ok string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("integrity_check = %q, %v", ok, err)
	}
	if n := count(t, db); n != 3 {
		t.Errorf("rows after the killed transaction = %d, want 3", n)
	}
}
