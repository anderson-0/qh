//go:build linux || darwin || windows

package rootvfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type nameCase struct {
	name string
	rel  string // "" means refused
}

func checkRel(t *testing.T, m mapping, cases []nameCase) {
	t.Helper()
	for _, c := range cases {
		rel, ok := m.rel(c.name)
		if c.rel == "" {
			if ok {
				t.Errorf("rel(%q) = %q, want refused", c.name, rel)
			}
			continue
		}
		if !ok || rel != c.rel {
			t.Errorf("rel(%q) = %q, %v, want %q", c.name, rel, ok, c.rel)
		}
	}
}

func TestNamesMapping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix names; TestNamesWindows covers Windows")
	}
	m := mapping{prefix: "/real/qh/a", fileRoot: "/link/qh/a"}
	checkRel(t, m, []nameCase{
		{"/real/qh/a/x.db", "x.db"},
		{"/link/qh/a/x.db", "x.db"},
		{"/real/qh/a/sub/x.db", "sub/x.db"},
		{"/link/qh/a/sub/x.db-journal", "sub/x.db-journal"},
		{"/real/qh/a/./x.db", "x.db"},
		{"/real/qh/a//x.db", "x.db"},
		{"//real//qh/a/x.db", "x.db"},
		{"/real/qh/a/x.db/", "x.db"},
		{"/real/qh/a/sub/../x.db", "x.db"},
		{"/real/qh/a/../a/x.db", "x.db"},
		{"/real/qh/a/../ab/x.db", ""},
		{"/real/qh/ab/x.db", ""},
		{"/link/qh/ab/x.db", ""},
		{"/real/qh/a/../../x.db", ""},
		{"/real/qh/a/../../../../etc/passwd", ""},
		{"/real/qh/a", ""},
		{"/real/qh/a/", ""},
		{"/real/qh/a/.", ""},
		{"/real/qh/a/sub/..", ""},
		{"/real/qh", ""},
		{"/other/x.db", ""},
		{"x.db", ""},
		{"a/x.db", ""},
		{"../a/x.db", ""},
		{"./x.db", ""},
		{"", ""},
	})
	if got, want := m.logical("sub/x.db"), "/real/qh/a/sub/x.db"; got != want {
		t.Errorf("logical = %q, want %q", got, want)
	}

	// A workspace directory at the volume root.
	checkRel(t, mapping{prefix: "/", fileRoot: "/"}, []nameCase{
		{"/x.db", "x.db"},
		{"/sub/x.db", "sub/x.db"},
		{"//x.db", "x.db"},
		{"/", ""},
		{"/..", ""},
	})
}

func TestNamesPrefix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix prefix; TestNamesWindows covers Windows")
	}
	dir := t.TempDir()
	m, err := newMapping(dir + "/")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// On macOS t.TempDir sits under /var, a link to /private/var.
	if m.prefix != resolved || m.fileRoot != dir {
		t.Errorf("mapping = %+v, want prefix %q and fileRoot %q", m, resolved, dir)
	}
	if _, err := newMapping("relative/dir"); err == nil {
		t.Error("newMapping accepted a relative directory")
	}
	if _, err := newMapping(filepath.Join(dir, "missing")); err == nil {
		t.Error("newMapping accepted a missing directory")
	}
}

// walkTree builds base/a (the workspace directory), base/ab (a sibling
// workspace) and base/outside, and returns the mapping and root for base/a.
func walkTree(t testing.TB) (m mapping, root *os.Root, dir string) {
	t.Helper()
	base := t.TempDir()
	dir = filepath.Join(base, "a")
	for _, d := range []string{"a/sub/inner", "ab", "outside"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a/x.db", "a/sub/y.db", "ab/z.db", "outside/secret.db"} {
		if err := os.WriteFile(filepath.Join(base, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		"rel.db":       "x.db",
		"subrel.db":    "sub/y.db",
		"dot.db":       "./sub/./y.db",
		"updown.db":    "sub/../x.db",
		"lnkdir":       "sub",
		"deep":         "sub/inner",
		"sub/back.db":  "../x.db",
		"dangling.db":  "nothere.db",
		"abs.db":       filepath.Join(dir, "x.db"),
		"absout.db":    filepath.Join(base, "outside", "secret.db"),
		"absmiss.db":   filepath.Join(base, "outside", "missing.db"),
		"out.db":       "../outside/secret.db",
		"outmiss.db":   "../outside/missing.db",
		"sibling.db":   "../ab/z.db",
		"updir":        "..",
		"outdir":       "../outside",
		"sub/out.db":   "../../outside/secret.db",
		"loop.db":      "loop.db",
		"sub/inner/up": "../../..",
	}
	// l1 -> l2 -> ... -> l8 -> x.db passes 8 links; m1 -> ... -> m9 -> x.db
	// passes 9.
	for i := 1; i < 8; i++ {
		links["l"+strconv.Itoa(i)] = "l" + strconv.Itoa(i+1)
	}
	links["l8"] = "x.db"
	for i := 1; i < 9; i++ {
		links["m"+strconv.Itoa(i)] = "m" + strconv.Itoa(i+1)
	}
	links["m9"] = "x.db"
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	m, err := newMapping(dir)
	if err != nil {
		t.Fatal(err)
	}
	root, err = os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return m, root, dir
}

func TestNamesWalk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows names are lexical; TestNamesWindows covers them")
	}
	m, root, dir := walkTree(t)
	var ops []string
	SetTestHook(func(op Op, name string) {
		if !filepath.IsLocal(name) {
			t.Errorf("hook %s got a name that is not local: %q", op, name)
		}
		ops = append(ops, string(op)+" "+name)
	})
	t.Cleanup(func() { SetTestHook(nil) })

	type want struct {
		rel     string // the expected root-relative result when no error is expected
		linked  bool
		outside bool // errOutside
		failed  bool // another error (SQLITE_CANTOPEN)
	}
	cases := []struct {
		name string
		want want
	}{
		{"x.db", want{rel: "x.db"}},
		{"sub/y.db", want{rel: "sub/y.db"}},
		{"missing.db", want{rel: "missing.db"}},
		{"new/dir/x.db", want{rel: "new/dir/x.db"}},
		{"x.db-journal", want{rel: "x.db-journal"}},
		{"rel.db", want{rel: "x.db", linked: true}},
		{"subrel.db", want{rel: "sub/y.db", linked: true}},
		{"dot.db", want{rel: "sub/y.db", linked: true}},
		{"updown.db", want{rel: "x.db", linked: true}},
		{"lnkdir/y.db", want{rel: "sub/y.db", linked: true}},
		{"lnkdir/missing.db", want{rel: "sub/missing.db", linked: true}},
		{"sub/back.db", want{rel: "x.db", linked: true}},
		{"dangling.db", want{rel: "nothere.db", linked: true}},
		{"l1", want{rel: "x.db", linked: true}},
		{"l8", want{rel: "x.db", linked: true}},
		{"m1", want{outside: true}},
		{"loop.db", want{outside: true}},
		{"abs.db", want{outside: true}},
		{"absout.db", want{outside: true}},
		{"absmiss.db", want{outside: true}},
		{"out.db", want{outside: true}},
		{"outmiss.db", want{outside: true}},
		{"sibling.db", want{outside: true}},
		{"updir/a/x.db", want{outside: true}},
		{"outdir/secret.db", want{outside: true}},
		{"outdir/missing.db", want{outside: true}},
		{"sub/out.db", want{outside: true}},
		{"sub/inner/up/a/x.db", want{outside: true}},
		{"x.db/y.db", want{failed: true}},
		// The name is cleaned before the walk, so ".." after a link is
		// resolved lexically: deep/../x.db is x.db here, while the native
		// unix VFS resolves deep first and returns sub/x.db.
		{"deep/../x.db", want{rel: "x.db"}},
		{"deep/x.db", want{rel: "sub/inner/x.db", linked: true}},
	}
	for _, c := range cases {
		for _, base := range []string{dir, m.prefix} {
			ops = ops[:0]
			name := base + "/" + c.name
			got, linked, err := m.fullPathname(root, name)
			switch {
			case c.want.outside:
				if err != errOutside {
					t.Errorf("fullPathname(%q) = %q, %v, %v; want errOutside", name, got, linked, err)
				}
			case c.want.failed:
				if err == nil || err == errOutside {
					t.Errorf("fullPathname(%q) = %q, %v, %v; want another error", name, got, linked, err)
				}
			default:
				wantName := m.prefix + "/" + c.want.rel
				if err != nil || got != wantName || linked != c.want.linked {
					t.Errorf("fullPathname(%q) = %q, %v, %v; want %q, %v", name, got, linked, err, wantName, c.want.linked)
				}
				if len(ops) == 0 || ops[len(ops)-1] != "fullpathname-end "+c.want.rel {
					t.Errorf("fullPathname(%q): hooks %q, want fullpathname-end last", name, ops)
				}
			}
		}
	}

	// Names refused by the mapping touch nothing.
	for _, name := range []string{dir, dir + "/..", dir + "/../ab/z.db", dir + "b/z.db", "x.db", "/"} {
		ops = ops[:0]
		if _, _, err := m.fullPathname(root, name); err != errOutside {
			t.Errorf("fullPathname(%q) err = %v, want errOutside", name, err)
		}
		if len(ops) != 0 {
			t.Errorf("fullPathname(%q) reached the root: %q", name, ops)
		}
	}

	// A link whose target is the workspace directory itself names no file.
	if err := os.Symlink(".", filepath.Join(dir, "self.db")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.fullPathname(root, dir+"/self.db"); err != errOutside {
		t.Errorf("fullPathname(self.db) err = %v, want errOutside", err)
	}
}

// TestNamesWalkSwap changes a directory the walk has already passed into a
// symlink just before the next Lstat, so os.Root meets the link itself.
func TestNamesWalkSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows names are lexical; TestNamesWindows covers them")
	}
	m, root, dir := walkTree(t)
	swap := filepath.Join(dir, "swap")
	cases := []struct {
		target  string
		outside bool // errOutside; otherwise another error (SQLITE_CANTOPEN)
	}{
		{"../outside", true},
		{"..", true},
		{"/etc", true},
		{filepath.Join(dir, "sub"), true},
		{"swap", true}, // a link to itself: os.Root stops with ELOOP
		{"x.db", false},
	}
	for _, c := range cases {
		if err := os.MkdirAll(swap, 0o755); err != nil {
			t.Fatal(err)
		}
		swapped := false
		SetTestHook(func(op Op, name string) {
			if op != OpLstat || name != "swap/y.db" || swapped {
				return
			}
			swapped = true
			if err := os.Remove(swap); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(c.target, swap); err != nil {
				t.Error(err)
			}
		})
		got, linked, err := m.fullPathname(root, dir+"/swap/y.db")
		SetTestHook(nil)
		if !swapped {
			t.Fatalf("target %q: the walk never reached swap/y.db", c.target)
		}
		if c.outside && err != errOutside {
			t.Errorf("target %q: fullPathname = %q, %v, %v; want errOutside", c.target, got, linked, err)
		}
		if !c.outside && (err == nil || err == errOutside) {
			t.Errorf("target %q: fullPathname = %q, %v, %v; want another error", c.target, got, linked, err)
		}
		if err := os.Remove(swap); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNamesLeavesRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the walk that uses it is Unix only")
	}
	_, root, _ := walkTree(t)
	for _, name := range []string{"..", "../outside/secret.db", "outdir/secret.db", "updir/a/x.db"} {
		if _, err := root.Lstat(name); !leavesRoot(err) {
			t.Errorf("Lstat(%q) err = %v, not recognized as leaving the root", name, err)
		}
	}
	for _, name := range []string{"missing.db", "x.db/y.db"} {
		if _, err := root.Lstat(name); err == nil || leavesRoot(err) {
			t.Errorf("Lstat(%q) err = %v, want an error that stays in the root", name, err)
		}
	}
	if leavesRoot(nil) || leavesRoot(errors.New("path escapes from parent")) {
		t.Error("leavesRoot matched an error that is not a PathError")
	}
}

func TestNamesWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path rules")
	}
	m, err := newMapping(`C:\qh\a\`)
	if err != nil {
		t.Fatal(err)
	}
	if m.prefix != `C:\qh\a` || m.fileRoot != `C:\qh\a` {
		t.Fatalf("mapping = %+v", m)
	}
	if _, err := newMapping(`C:qh\a`); err == nil {
		t.Error("newMapping accepted a drive-relative directory")
	}
	// Since Windows 11, reserved names with an extension are ordinary names.
	nulDB := ""
	if filepath.IsLocal("NUL.db") {
		nulDB = `C:\qh\a\NUL.db`
	}
	cases := []struct{ name, want string }{
		{`C:\qh\a\x.db`, `C:\qh\a\x.db`},
		{`/C:/qh/a/x.db`, `C:\qh\a\x.db`},
		{`/c:/qh/a/sub/x.db`, `C:\qh\a\sub\x.db`},
		{`C:/qh/a\sub/x.db`, `C:\qh\a\sub\x.db`},
		{`C:\qh\a\\sub\.\x.db`, `C:\qh\a\sub\x.db`},
		{`C:\qh\a\sub\..\x.db`, `C:\qh\a\x.db`},
		{`C:\qh\a\x.db\`, `C:\qh\a\x.db`},
		{`c:\QH\A\X.db`, `C:\qh\a\X.db`},
		{`C:\qh\a\NUL.db`, nulDB},
		{`C:\qh\a`, ""},
		{`C:\qh\a\.`, ""},
		{`C:\qh\ab\x.db`, ""},
		{`C:\qh\a\..\ab\x.db`, ""},
		{`C:\qh\a\..\..\x.db`, ""},
		{`D:\qh\a\x.db`, ""},
		{`\qh\a\x.db`, ""},
		{`/qh/a/x.db`, ""},
		{`C:x.db`, ""},
		{`C:qh\a\x.db`, ""},
		{`x.db`, ""},
		{`\\?\C:\qh\a\x.db`, ""},
		{`/\\?\C:\qh\a\x.db`, ""},
		{`\\.\C:\qh\a\x.db`, ""},
		{`\\server\share\qh\a\x.db`, ""},
		{`C:\qh\a\x.db:s`, ""},
		{`C:\qh\a\x.db:s:$DATA`, ""},
		{`C:\qh\a\CON`, ""},
		{`C:\qh\a\sub\nul`, ""},
		{`C:\qh\a\COM1`, ""},
	}
	check := func(m mapping, cases []struct{ name, want string }) {
		t.Helper()
		for _, c := range cases {
			got, linked, err := m.fullPathname(nil, c.name)
			if c.want == "" {
				if err != errOutside {
					t.Errorf("fullPathname(%q) = %q, %v; want errOutside", c.name, got, err)
				}
				continue
			}
			if err != nil || got != c.want || linked {
				t.Errorf("fullPathname(%q) = %q, %v, %v; want %q", c.name, got, linked, err, c.want)
			}
		}
	}
	check(m, cases)

	// A workspace directory given as a UNC path or with a \\?\ prefix.
	unc, err := newMapping(`\\server\share\qh\a`)
	if err != nil {
		t.Fatal(err)
	}
	check(unc, []struct{ name, want string }{
		{`//server/share/qh/a/x.db`, `\\server\share\qh\a\x.db`},
		{`\\SERVER\share\qh\a\sub\x.db`, `\\server\share\qh\a\sub\x.db`},
		{`\\server\share\qh\ab\x.db`, ""},
		{`\\server\other\qh\a\x.db`, ""},
		{`C:\qh\a\x.db`, ""},
	})
	long, err := newMapping(`\\?\C:\qh\a`)
	if err != nil {
		t.Fatal(err)
	}
	check(long, []struct{ name, want string }{
		{`/\\?\C:\qh\a\x.db`, `\\?\C:\qh\a\x.db`},
		{`\\?\C:\qh\a\sub\x.db`, `\\?\C:\qh\a\sub\x.db`},
		{`\\?\C:\qh\ab\x.db`, ""},
		{`C:\qh\a\x.db`, ""},
	})
}

func FuzzMapping(f *testing.F) {
	var (
		m    mapping
		root *os.Root
		dir  string
	)
	if runtime.GOOS == "windows" {
		// Windows names are lexical, so no tree is needed.
		dir = f.TempDir()
		var err error
		if m, err = newMapping(dir); err != nil {
			f.Fatal(err)
		}
	} else {
		m, root, dir = walkTree(f)
	}
	for _, s := range []string{
		"x.db", "sub/y.db", "../ab/z.db", "lnkdir/y.db", "out.db", "m1", "updir/a/x.db",
		"deep/../x.db", "./x.db", "//x.db", "x.db/", `sub\y.db`, "x.db:s", "NUL.db", "",
	} {
		f.Add(dir + "/" + s)
		f.Add(m.prefix + "/" + s)
		f.Add(s)
	}
	f.Add(`C:\x.db`)
	f.Add(`/C:/x.db`)
	f.Add(`\\?\C:\x.db`)
	f.Fuzz(func(t *testing.T, name string) {
		SetTestHook(func(op Op, rel string) {
			if !filepath.IsLocal(rel) {
				t.Errorf("hook %s got a name that is not local: %q", op, rel)
			}
		})
		defer SetTestHook(nil)

		if rel, ok := m.rel(name); ok {
			if !filepath.IsLocal(rel) {
				t.Errorf("rel(%q) = %q, not local", name, rel)
			}
			if again, ok := m.rel(m.logical(rel)); !ok || again != rel {
				t.Errorf("rel(logical(%q)) = %q, %v", rel, again, ok)
			}
		}
		got, _, err := m.fullPathname(root, name)
		if err != nil {
			return
		}
		rel, ok := m.rel(got)
		if !ok || !strings.HasPrefix(got, m.prefix) {
			t.Errorf("fullPathname(%q) = %q, not under the root", name, got)
		}
		if got != m.logical(rel) {
			t.Errorf("fullPathname(%q) = %q, not a logical name", name, got)
		}
	})
}
