package rootvfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// errOutside reports a name that does not stay inside the workspace
// directory: not absolute, not under it, an absolute or outside symlink, or
// too many links. The VFS answers it with SQLITE_AUTH and nothing else.
var errOutside = errors.New("rootvfs: name is outside the workspace directory")

// mapping holds what a generation needs to place names under its root.
type mapping struct {
	prefix   string // logical prefix: EvalSymlinks(FileRoot) on Unix, FileRoot on Windows
	fileRoot string // FileRoot as configured, cleaned
}

// rel maps an absolute name from SQLite to a root-relative path. ok is false
// for a name outside the root: not absolute, not lexically under prefix or
// fileRoot after filepath.Clean, or a remainder that filepath.IsLocal
// rejects. The root itself has an empty remainder, so it is refused too: no
// SQLite file is the workspace directory.
func (m mapping) rel(name string) (rel string, ok bool) {
	if !filepath.IsAbs(name) {
		return "", false
	}
	clean := filepath.Clean(name)
	for _, dir := range [...]string{m.prefix, m.fileRoot} {
		if rest, ok := under(clean, dir); ok && filepath.IsLocal(rest) {
			return rest, true
		}
	}
	return "", false
}

// logical returns the logical name of a root-relative path.
func (m mapping) logical(rel string) string {
	return filepath.Join(m.prefix, rel)
}

// under returns the part of the clean name after the directory dir, or false
// when name is not below dir. Windows compares without case, as filepath.Rel
// does there, so the engine's lexical check and the VFS agree.
func under(name, dir string) (string, bool) {
	if dir == "" || len(name) <= len(dir) || !sameName(name[:len(dir)], dir) {
		return "", false
	}
	if os.IsPathSeparator(dir[len(dir)-1]) {
		// dir is a volume root such as / or C:\.
		return name[len(dir):], true
	}
	if !os.IsPathSeparator(name[len(dir)]) {
		return "", false
	}
	return name[len(dir)+1:], true
}

func sameName(a, b string) bool {
	if filepath.Separator == '\\' {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// leavesRoot reports whether err is os.Root's refusal of a name that leaves
// the root. The os package does not export that error, so this matches its
// text; TestNamesLeavesRoot checks it on the pinned Go version.
func leavesRoot(err error) bool {
	var pe *fs.PathError
	return errors.As(err, &pe) && pe.Err != nil && pe.Err.Error() == "path escapes from parent"
}
