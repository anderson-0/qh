//go:build windows

package rootvfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// newMapping records the logical prefix of fileRoot, an absolute directory.
// Native Windows names are lexical, so the prefix is fileRoot as given.
func newMapping(fileRoot string) (mapping, error) {
	if !filepath.IsAbs(fileRoot) {
		return mapping{}, fmt.Errorf("rootvfs: workspace directory %q is not absolute", fileRoot)
	}
	root := filepath.Clean(fileRoot)
	return mapping{prefix: root, fileRoot: root}, nil
}

// fullPathname is xFullPathname on Windows. Like winFullPathnameNoMutex it is
// lexical only, so sidecars sit next to the name used. It drops a "/" in
// front of a drive letter (/C:/x) or a \\?\ prefix, as SQLite's Windows VFS
// does for URI paths, turns "/" into "\" and cleans the name. A name outside
// the root returns errOutside. No link is followed, so linked is false.
func (m mapping) fullPathname(_ *os.Root, name string) (logical string, linked bool, err error) {
	if len(name) > 1 && name[0] == '/' && (driveColon(name[1:]) || strings.HasPrefix(name[1:], `\\?\`)) {
		name = name[1:]
	}
	name = strings.ReplaceAll(name, "/", `\`)
	rel, ok := m.rel(name)
	if !ok {
		return "", false, errOutside
	}
	testHook(OpFullPathEnd, rel)
	return m.logical(rel), false, nil
}

// driveColon reports whether s starts with a drive letter and a colon, as
// winIsDriveLetterAndColon does.
func driveColon(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ('a' <= s[0] && s[0] <= 'z' || 'A' <= s[0] && s[0] <= 'Z')
}
