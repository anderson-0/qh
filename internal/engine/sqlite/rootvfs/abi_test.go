package rootvfs

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"modernc.org/libc"
	lib "modernc.org/sqlite/lib"
)

// pinHint is the failure advice for any change of the pinned driver.
const pinHint = "this package depends on the pinned driver's internals; rerun the full rootvfs suite and the Windows evidence gate before changing the pins"

// TestPins checks that the driver and SQLite are the versions this package
// was written and measured against. The layouts themselves are checked at
// compile time in abi.go.
func TestPins(t *testing.T) {
	if lib.SQLITE_VERSION_NUMBER != 3053004 {
		t.Errorf("SQLITE_VERSION_NUMBER = %d, want 3053004; %s", lib.SQLITE_VERSION_NUMBER, pinHint)
	}
	tls := libc.NewTLS()
	defer tls.Close()
	if v := lib.Xsqlite3_libversion_number(tls); v != 3053004 {
		t.Errorf("sqlite3_libversion_number() = %d, want 3053004; %s", v, pinHint)
	}

	want := map[string]string{
		"modernc.org/sqlite": "v1.60.1",
		"modernc.org/libc":   "v1.77.1",
	}
	got := map[string]string{}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Replace != nil {
				d = d.Replace
			}
			got[d.Path] = d.Version
		}
	}
	if !hasAll(got, want) {
		got = goModVersions(t)
	}
	for path, v := range want {
		if got[path] != v {
			t.Errorf("%s is %q, want %s; %s", path, got[path], v, pinHint)
		}
	}
}

func hasAll(got, want map[string]string) bool {
	for path := range want {
		if _, ok := got[path]; !ok {
			return false
		}
	}
	return true
}

// goModVersions reads the required versions from the module's go.mod, for a
// test binary built without dependency information.
func goModVersions(t *testing.T) map[string]string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
	f, err := os.Open(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 0 && fields[0] == "require" {
			fields = fields[1:]
		}
		if len(fields) >= 2 && strings.HasPrefix(fields[1], "v") {
			got[fields[0]] = fields[1]
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}
