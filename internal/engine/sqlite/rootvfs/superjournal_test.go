//go:build linux || darwin

package rootvfs

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	lib "modernc.org/sqlite/lib"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
)

// journalMagic opens every journal header SQLite has synced, and closes the
// record that names a super-journal.
var journalMagic = []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}

// superJournalFlags are the flags SQLite opens a super-journal, and each child
// journal it lists, with while it plays back a hot journal (pager_delsuper).
const superJournalFlags = lib.SQLITE_OPEN_READONLY | lib.SQLITE_OPEN_SUPER_JOURNAL

// hotHeader reports whether the journal at path exists and starts with a
// synced header, which makes it hot when no process holds RESERVED on its
// database.
func hotHeader(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && bytes.HasPrefix(b, journalMagic)
}

// superRecord returns the record SQLite appends to a journal to name its
// super-journal (writeSuperJournal): the lock-byte page number, the name, the
// name's length and checksum, and the journal magic. Names are ASCII, so the
// checksum is the same whether C's char is signed or not.
func superRecord(t *testing.T, name string, pageSize int) []byte {
	t.Helper()
	b := binary.BigEndian.AppendUint32(nil, uint32(pendingByte/pageSize+1))
	b = append(b, name...)
	var sum uint32
	for i := range len(name) {
		if name[i] >= 0x80 {
			t.Fatalf("super-journal name %q is not ASCII", name)
		}
		sum += uint32(name[i])
	}
	b = binary.BigEndian.AppendUint32(b, uint32(len(name)))
	b = binary.BigEndian.AppendUint32(b, sum)
	return append(b, journalMagic...)
}

// superName returns the super-journal name recorded at the end of the
// journal at path, or "" if it names none or is missing, as readSuperJournal
// reads it.
func superName(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	n := len(b)
	if n < 16 || !bytes.Equal(b[n-8:], journalMagic) {
		return ""
	}
	size := int(binary.BigEndian.Uint32(b[n-16:]))
	if size == 0 || size > n-16 {
		return ""
	}
	name := b[n-16-size : n-16]
	sum := binary.BigEndian.Uint32(b[n-12:])
	for _, c := range name {
		sum -= uint32(c)
	}
	if sum != 0 {
		return ""
	}
	return string(name)
}

// TestSuperJournalOutsideNames plays back a hot journal whose super-journal
// record names a file outside the workspace directory: in another directory
// or a sibling workspace, existing or missing, or spelled with "..". Each is
// treated as a missing super-journal, so the journal is not played back but
// finalized, as SQLite does natively when the super-journal is gone. The
// outcome, the error and the operations on the workspace directory are the
// same whether the outside file exists or not, and nothing outside is
// touched.
func TestSuperJournalOutsideNames(t *testing.T) {
	// A crashed write with dirty pages spilled to the database, in a
	// directory nothing watches. Every case starts from these bytes.
	scratch := t.TempDir()
	src := filepath.Join(scratch, "x.db")
	nativeExec(t, src, "PRAGMA journal_mode=DELETE", "CREATE TABLE t (id INTEGER PRIMARY KEY, v BLOB)",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 100) INSERT INTO t (v) SELECT randomblob(64) FROM c")
	h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActCrash, DB: src, Rows: 200})
	if line := h.Line(t); line != "ready" {
		t.Fatalf("helper: %q", line)
	}
	h.Kill()
	dbBytes, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if !hotHeader(src + "-journal") {
		t.Fatal("the crashed writer left no synced journal")
	}
	journal, err := os.ReadFile(src + "-journal")
	if err != nil {
		t.Fatal(err)
	}
	crashed := sha256.Sum256(dbBytes)

	type outcome struct {
		query, check string
		journalLeft  bool
		db           [sha256.Size]byte
	}
	// run plays the journal back through a generation, with the super-journal
	// record naming name(e). It returns the outcome and the root operations.
	run := func(t *testing.T, name func(e *env) string, extra func(t *testing.T, e *env)) (outcome, []string) {
		e := newEnv(t, func(t *testing.T, e *env) {
			if extra != nil {
				extra(t, e)
			}
			if err := os.WriteFile(e.db, dbBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			j := append(slices.Clone(journal), superRecord(t, name(e), 4096)...)
			if err := os.WriteFile(e.db+"-journal", j, 0o644); err != nil {
				t.Fatal(err)
			}
			if got := superName(e.db + "-journal"); got != name(e) {
				t.Fatalf("crafted journal names %q, want %q", got, name(e))
			}
		})
		hook := traceHook(t)
		g, db := e.openDB(t, e.db, false, 1)
		var o outcome
		var n int
		if err := db.QueryRow("SELECT count(*) FROM t").Scan(&n); err != nil {
			o.query = "error: " + err.Error()
		} else {
			o.query = fmt.Sprint(n)
		}
		if err := db.QueryRow("PRAGMA integrity_check").Scan(&o.check); err != nil {
			o.check = "error: " + err.Error()
		}
		db.Close()
		g.Close()
		waitClosed(t, g.Closed())
		_, err := os.Lstat(e.db + "-journal")
		o.journalLeft = err == nil
		b, err := os.ReadFile(e.db)
		if err != nil {
			t.Fatal(err)
		}
		o.db = sha256.Sum256(b)
		return o, hook.list()
	}

	// The reference: an in-root super-journal name that does not exist.
	var want outcome
	t.Run("in-root missing", func(t *testing.T) {
		want, _ = run(t, func(e *env) string { return filepath.Join(e.root, "x.db-mj0123456789") }, nil)
	})
	if want.journalLeft || want.db != crashed {
		t.Fatalf("with a missing super-journal the journal is left (%v) or the database changed (%v); want it finalized and not played back",
			want.journalLeft, want.db != crashed)
	}
	t.Logf("not played back: count %s, integrity_check %q", want.query, want.check)

	// The control: an in-root super-journal that lists the journal makes
	// SQLite play it back, so the crafted record is read.
	t.Run("in-root existing", func(t *testing.T) {
		got, _ := run(t, func(e *env) string { return filepath.Join(e.root, "x.db-mjreal") }, func(t *testing.T, e *env) {
			if err := os.WriteFile(filepath.Join(e.root, "x.db-mjreal"), []byte(e.db+"-journal\x00"), 0o644); err != nil {
				t.Fatal(err)
			}
		})
		if got.journalLeft || got.db == crashed || got.query != "100" || got.check != "ok" {
			t.Errorf("outcome %+v; want the journal played back: 100 rows, ok", got)
		}
	})

	// Native SQLite does the same with a missing super-journal.
	t.Run("native missing", func(t *testing.T) {
		dir := t.TempDir()
		db := filepath.Join(dir, "x.db")
		if err := os.WriteFile(db, dbBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		j := append(slices.Clone(journal), superRecord(t, filepath.Join(dir, "x.db-mj0123456789"), 4096)...)
		if err := os.WriteFile(db+"-journal", j, 0o644); err != nil {
			t.Fatal(err)
		}
		h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActHold, DB: db, Mode: "shared"})
		if line := h.Line(t); line != "ready" {
			t.Fatalf("native read: %q", line)
		}
		h.Wait(t)
		if _, err := os.Lstat(db + "-journal"); err == nil {
			t.Error("native SQLite left the journal")
		}
		b, err := os.ReadFile(db)
		if err != nil {
			t.Fatal(err)
		}
		if sha256.Sum256(b) != want.db {
			t.Error("native SQLite left a different database")
		}
	})

	cases := []struct {
		name  string
		super func(e *env) string
		extra func(t *testing.T, e *env)
	}{
		{"outside existing", func(e *env) string { return filepath.Join(e.out, "exist.db") }, nil},
		{"outside missing", func(e *env) string { return filepath.Join(e.out, "missing.db") }, nil},
		{"sibling existing", func(e *env) string { return filepath.Join(e.sib, "exist.db") }, nil},
		{"sibling missing", func(e *env) string { return filepath.Join(e.sib, "missing.db") }, nil},
		{"dot-dot existing", func(e *env) string { return e.root + "/../../outside/exist.db" }, nil},
		{"dot-dot missing", func(e *env) string { return e.root + "/../../outside/missing.db" }, nil},
		{"relative", func(e *env) string { return "../outside/exist.db" }, nil},
	}
	var ops [][]string
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, o := run(t, c.super, c.extra)
			if got != want {
				t.Errorf("outcome %+v, want %+v", got, want)
			}
			ops = append(ops, o)
		})
	}
	for i := 1; i < len(ops); i++ {
		if !slices.Equal(ops[i], ops[0]) {
			t.Errorf("%s: root operations differ from %s:\n\t%s\nwant\n\t%s", cases[i].name, cases[0].name,
				strings.Join(ops[i], "\n\t"), strings.Join(ops[0], "\n\t"))
		}
	}

	// An in-root name that is a symlink to an outside file is not followed
	// out of the workspace directory either.
	for _, target := range []string{"exist.db", "missing.db"} {
		t.Run("in-root link to outside "+target, func(t *testing.T) {
			got, _ := run(t, func(e *env) string { return filepath.Join(e.root, "x.db-mjlink") }, func(t *testing.T, e *env) {
				if err := os.Symlink(filepath.Join(e.out, target), filepath.Join(e.root, "x.db-mjlink")); err != nil {
					t.Fatal(err)
				}
			})
			if got != want {
				t.Errorf("outcome %+v, want %+v", got, want)
			}
		})
	}
}

// TestSuperJournalPlayback kills a native process in the middle of a commit
// that spans two databases in the workspace directory, at a point where the
// super-journal exists and the first database's journal names it. Opening
// both databases through generations plays the journals back as SQLite does
// natively: the transaction is undone in both, the super-journal is removed
// once no child journal needs it, and the super-journal and child journals
// are read through the generation with read-only super-journal opens. It runs
// with the workspace directory spelled plainly and through a symlink.
func TestSuperJournalPlayback(t *testing.T) {
	plain, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(plain, linked); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, base string }{{"plain", filepath.Join(plain, "a")}, {"under symlink", filepath.Join(linked, "b")}} {
		t.Run(c.name, func(t *testing.T) {
			var crash superCrash
			e := newEnvIn(t, c.base, func(t *testing.T, e *env) {
				crash = crashInSuperCommit(t, e)
			})
			super := crash.super
			y := filepath.Join(e.root, "y.db")
			o := traceOpens(t)

			_, xdb := e.openDB(t, e.db, false, 1)
			nx, icx := countAndCheck(t, xdb)
			_, ydb := e.openDB(t, y, false, 1)
			ny, icy := countAndCheck(t, ydb)
			if icx != "ok" || icy != "ok" {
				t.Errorf("integrity_check: %q and %q", icx, icy)
			}
			if nx != ny || nx < 10 {
				t.Errorf("after playback x.db has %d rows and y.db %d; want the same committed count", nx, ny)
			}
			// SQLite keeps the super-journal while a child journal names it,
			// and y.db's journal is played back only if it is hot.
			_, err := os.Lstat(super)
			if left := crash.yNames && !crash.yHot; left != (err == nil) {
				t.Errorf("super-journal left: %v, want %v (y.db journal hot %v, names it %v)", err == nil, left, crash.yHot, crash.yNames)
			}
			if _, err := os.Lstat(e.db + "-journal"); err == nil && hotHeader(e.db+"-journal") {
				t.Error("x.db still has a hot journal")
			}

			var sawSuper, sawChild bool
			for _, c := range o.list() {
				if c.flags&lib.SQLITE_OPEN_SUPER_JOURNAL == 0 {
					continue
				}
				if c.flags != superJournalFlags {
					t.Errorf("super-journal open of %s with flags %#x, want %#x", c.rel, c.flags, superJournalFlags)
				}
				switch c.rel {
				case filepath.Base(super):
					sawSuper = true
				case "y.db-journal":
					sawChild = true
				}
			}
			if !sawSuper || !sawChild {
				t.Errorf("read the super-journal: %v, its child journal: %v; want both through the generation", sawSuper, sawChild)
			}
		})
	}
}

// superCrash is the state a kill inside a two-database commit left.
type superCrash struct {
	super        string // the super-journal's path
	yHot, yNames bool   // y.db's journal is hot; it names the super-journal
}

// crashInSuperCommit creates x.db and y.db in e's workspace directory and
// runs a native writer that commits to both in one transaction, until a kill
// lands after the super-journal was written and x.db's journal names it, but
// before the commit finished.
func crashInSuperCommit(t *testing.T, e *env) superCrash {
	t.Helper()
	y := filepath.Join(e.root, "y.db")
	const attempts = 100
	for i := range attempts {
		olds, err := filepath.Glob(filepath.Join(e.root, "*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range olds {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []string{e.db, y} {
			nativeExec(t, p, "PRAGMA journal_mode=DELETE", "CREATE TABLE t (id INTEGER PRIMARY KEY, v BLOB)",
				"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i < 10) INSERT INTO t (v) SELECT randomblob(16) FROM c")
		}
		h := rootvfstest.StartHelper(t, rootvfstest.Script{Action: rootvfstest.ActWrite, DB: e.db, Attach: y, Rows: 1 << 30, Busy: 5 * time.Second})
		time.Sleep(time.Duration(5+rand.IntN(40)) * time.Millisecond)
		h.Kill()

		supers, err := filepath.Glob(e.db + "-mj*")
		if err != nil {
			t.Fatal(err)
		}
		if len(supers) != 1 {
			continue
		}
		if _, err := os.Stat(y + "-journal"); err != nil {
			continue
		}
		if !hotHeader(e.db+"-journal") || filepath.Base(superName(e.db+"-journal")) != filepath.Base(supers[0]) {
			continue
		}
		c := superCrash{super: supers[0], yHot: hotHeader(y + "-journal"), yNames: superName(y+"-journal") != ""}
		t.Logf("attempt %d: y.db journal hot %v, names the super-journal %v", i+1, c.yHot, c.yNames)
		return c
	}
	t.Fatalf("no kill landed inside a two-database commit in %d attempts", attempts)
	return superCrash{}
}
