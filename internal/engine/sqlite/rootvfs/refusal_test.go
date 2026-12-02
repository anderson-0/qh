//go:build linux || darwin

package rootvfs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	lib "modernc.org/sqlite/lib"
)

// outLink is a name in the workspace directory that leads out of it.
// name is root-relative. real creates a database at name, which plant
// later replaces with the link, so that the same name can be opened first
// and then changed under an open pool. plant creates the link for target,
// "exist" or "missing": what lies outside at the end of the link exists or
// not.
type outLink struct {
	kind   string
	name   string
	parent bool // the link is a directory above the file, not the file
	real   func(t *testing.T, e *env)
	plant  func(t *testing.T, e *env, target string)
}

// realDB creates a database with 3 rows at rel in the workspace directory.
func realDB(rel string) func(t *testing.T, e *env) {
	return func(t *testing.T, e *env) {
		path := filepath.Join(e.root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		fixture(3)(t, &env{db: path})
	}
}

// outsideFile is the outside sentinel file for target, which exists or is
// missing.
func outsideFile(target string) string {
	if target == "exist" {
		return "exist.db"
	}
	return "missing.db"
}

var outLinks = []outLink{
	{kind: "absolute", name: "l.db", real: realDB("l.db"), plant: func(t *testing.T, e *env, target string) {
		symlink(t, filepath.Join(e.out, outsideFile(target)), filepath.Join(e.root, "l.db"))
	}},
	{kind: "relative", name: "l.db", real: realDB("l.db"), plant: func(t *testing.T, e *env, target string) {
		symlink(t, "../../outside/"+outsideFile(target), filepath.Join(e.root, "l.db"))
	}},
	{kind: "sibling", name: "l.db", real: realDB("l.db"), plant: func(t *testing.T, e *env, target string) {
		symlink(t, "../wsb/"+outsideFile(target), filepath.Join(e.root, "l.db"))
	}},
	{kind: "absolute inside", name: "l.db", real: realDB("l.db"), plant: func(t *testing.T, e *env, target string) {
		// An absolute target is refused even when it lies inside.
		in := "x.db"
		if target != "exist" {
			in = "missing.db"
		}
		symlink(t, filepath.Join(e.root, in), filepath.Join(e.root, "l.db"))
	}},
	{kind: "parent", name: "p/inner.db", parent: true, real: realDB("p/inner.db"), plant: func(t *testing.T, e *env, target string) {
		dir := "existdir" // holds inner.db
		if target != "exist" {
			dir = "missing.db"
		}
		symlink(t, "../../outside/"+dir, filepath.Join(e.root, "p"))
	}},
	{kind: "chain of 7", name: "s0", real: realDB("s0"), plant: func(t *testing.T, e *env, target string) {
		// Within the link limit, so the walk reads every link and reaches
		// the last target.
		for i := range 6 {
			symlink(t, "s"+strconv.Itoa(i+1), filepath.Join(e.root, "s"+strconv.Itoa(i)))
		}
		symlink(t, "../../outside/"+outsideFile(target), filepath.Join(e.root, "s6"))
	}},
	{kind: "chain", name: "c0", real: realDB("c0"), plant: func(t *testing.T, e *env, target string) {
		for i := range 9 {
			symlink(t, "c"+strconv.Itoa(i+1), filepath.Join(e.root, "c"+strconv.Itoa(i)))
		}
		symlink(t, "../../outside/"+outsideFile(target), filepath.Join(e.root, "c9"))
	}},
}

// TestRefusalTable checks, for each kind of name that leads out of the
// workspace directory and for an existing and a missing target outside, the
// first open of the name, a pool growth after the name changed under an
// open pool, and each path method called with the name. Each pair of runs
// gives the same result codes, the same error text and the same root
// operations, and nothing outside is touched (the env's sentinels,
// tripwire and descriptor audit).
func TestRefusalTable(t *testing.T) {
	ctx := context.Background()
	type result struct {
		first, growth          string // error texts
		firstRC, growthRC      int
		full, access, open, rm int32
		ops                    []string
	}
	// normalize hides which target a root operation's name reached.
	normalize := func(ops []string) []string {
		r := strings.NewReplacer("exist.db", "*", "missing.db", "*", "existdir", "*")
		out := make([]string, len(ops))
		for i, op := range ops {
			out[i] = r.Replace(op)
		}
		return out
	}
	for _, k := range outLinks {
		t.Run(k.kind, func(t *testing.T) {
			var results []result
			for _, target := range []string{"exist", "missing"} {
				var r result
				e := newEnv(t, func(t *testing.T, e *env) {
					fixture(3)(t, e)
					k.real(t, e)
				})
				path := filepath.Join(e.root, k.name)
				moveAside := func() {
					top := strings.Split(k.name, "/")[0]
					if err := os.Rename(filepath.Join(e.root, top), filepath.Join(e.root, top+".moved")); err != nil {
						t.Fatal(err)
					}
				}

				// Growth: the name is a database while the first connection
				// opens, then becomes the link.
				_, db := e.openDB(t, path, false, 2)
				hold, err := db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				moveAside()
				k.plant(t, e, target)
				h := traceHook(t)
				c, err := db.Conn(ctx)
				if err == nil {
					c.Close()
					t.Fatal("growth opened the name")
				}
				r.growth, r.growthRC = err.Error(), sqliteCode(err)
				r.ops = append(r.ops, h.list()...)
				hold.Close()
				db.Close()

				// First open of the name as it is now.
				h.reset()
				g, db := e.openDB(t, path, false, 1)
				err = db.PingContext(ctx)
				if err == nil {
					t.Fatal("the first open opened the name")
				}
				r.first, r.firstRC = err.Error(), sqliteCode(err)
				r.ops = append(r.ops, "--")
				r.ops = append(r.ops, h.list()...)

				// The path methods, with the delete last.
				h.reset()
				name := g.m.prefix + "/" + k.name
				_, r.full = callFullPathname(g, name, 513)
				res, rc := callAccess(g, name, lib.SQLITE_ACCESS_EXISTS)
				r.access = res<<16 | rc
				r.open, _ = callOpen(g, name, lib.SQLITE_OPEN_SUPER_JOURNAL|lib.SQLITE_OPEN_READONLY)
				r.rm = callDelete(g, name, false)
				r.ops = append(r.ops, "--")
				r.ops = append(r.ops, h.list()...)
				r.ops = normalize(r.ops)

				// The database the name held before is intact.
				top := strings.Split(k.name, "/")[0]
				e.checkDB(t, filepath.Join(e.root, top+".moved", strings.TrimPrefix(k.name, top)), 3)
				results = append(results, r)

				if r.firstRC != lib.SQLITE_AUTH || r.growthRC != lib.SQLITE_AUTH {
					t.Errorf("%s: first open %q, growth %q; want SQLITE_AUTH", target, r.first, r.growth)
				}
				wantOpen, wantRm := int32(lib.SQLITE_CANTOPEN), int32(lib.SQLITE_OK)
				if k.parent {
					// The directory open leaves the root; nothing is
					// removed.
					wantOpen, wantRm = lib.SQLITE_AUTH, lib.SQLITE_IOERR_DELETE_NOENT
				}
				if r.full != lib.SQLITE_AUTH || r.access != 0 || r.open != wantOpen || r.rm != wantRm {
					t.Errorf("%s: xFullPathname %d, xAccess %#x, xOpen %d, xDelete %d; want %d, 0, %d, %d",
						target, r.full, r.access, r.open, r.rm, lib.SQLITE_AUTH, wantOpen, wantRm)
				}
				if !k.parent {
					// The delete removed the link itself.
					if _, err := os.Lstat(path); err == nil {
						t.Errorf("%s: the link is still there after xDelete", target)
					}
				}
			}
			a, b := results[0], results[1]
			if a.first != b.first || a.growth != b.growth {
				t.Errorf("errors differ: first open %q and %q, growth %q and %q", a.first, b.first, a.growth, b.growth)
			}
			if a.full != b.full || a.access != b.access || a.open != b.open || a.rm != b.rm {
				t.Errorf("path methods differ: %+v and %+v", a, b)
			}
			if !slices.Equal(a.ops, b.ops) {
				t.Errorf("root operations differ:\n%q\n%q", a.ops, b.ops)
			}
		})
	}
}
