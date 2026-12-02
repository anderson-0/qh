package rootvfstest

import (
	"path/filepath"
	"strings"
	"testing"
)

// Audit fails t if any descriptor that list returns resolves to a file
// outside the allowed directories, such as the workspace directory and
// os.TempDir(). list is the package's own listing of the descriptors it
// holds; Audit takes it as an argument so that this package never imports
// the package under test.
func Audit(t testing.TB, list func() []uintptr, allowed ...string) {
	t.Helper()
	var dirs []string
	for _, d := range allowed {
		forms, err := dirForms(d)
		if err != nil {
			t.Fatalf("rootvfstest: audit directory: %v", err)
		}
		dirs = append(dirs, forms...)
	}
	for _, fd := range list() {
		p, err := fdPath(fd)
		if err != nil {
			t.Errorf("descriptor %d: %v", fd, err)
			continue
		}
		n, err := normalize(p)
		if err != nil {
			t.Errorf("descriptor %d (%s): %v", fd, p, err)
			continue
		}
		if !within(n, dirs) {
			t.Errorf("descriptor %d is %s, outside %s", fd, p, strings.Join(allowed, ", "))
		}
	}
}

// within reports whether the normalized name n is one of dirs or lies under
// one of them.
func within(n string, dirs []string) bool {
	for _, d := range dirs {
		if n == d || strings.HasPrefix(n, strings.TrimSuffix(d, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
