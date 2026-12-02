//go:build linux || darwin

package rootvfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// maxLinks is how many symlinks one name may pass through, as os.Root allows.
const maxLinks = 8

// newMapping records the logical prefix of fileRoot, an absolute directory.
// Native writers record resolved names, and fileRoot may sit under a link
// such as macOS /var, so the prefix is fileRoot with its symlinks resolved.
// The directories above the workspace directory are trusted.
func newMapping(fileRoot string) (mapping, error) {
	if !filepath.IsAbs(fileRoot) {
		return mapping{}, fmt.Errorf("rootvfs: workspace directory %q is not absolute", fileRoot)
	}
	root := filepath.Clean(fileRoot)
	prefix, err := filepath.EvalSymlinks(root)
	if err != nil {
		return mapping{}, err
	}
	return mapping{prefix: prefix, fileRoot: root}, nil
}

// fullPathname is xFullPathname on Unix. Like the native unix VFS, it
// resolves symlinks component by component, so sidecars sit next to the real
// file. It cleans name lexically first, then walks inside root with Lstat and
// Readlink. Relative targets are spliced in. Absolute targets, targets that
// leave the root and more than maxLinks links return errOutside. A missing
// component is kept as it is, as native does. linked reports whether a link
// was followed (SQLITE_OK_SYMLINK). Other errors mean SQLITE_CANTOPEN.
func (m mapping) fullPathname(root *os.Root, name string) (logical string, linked bool, err error) {
	rel, ok := m.rel(name)
	if !ok {
		return "", false, errOutside
	}
	var done []string // resolved components
	todo := strings.Split(rel, "/")
	links := 0
	for len(todo) > 0 {
		c := todo[0]
		todo = todo[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(done) == 0 {
				return "", false, errOutside
			}
			done = done[:len(done)-1]
			continue
		}
		next := path.Join(path.Join(done...), c)
		testHook(OpLstat, next)
		fi, err := root.Lstat(next)
		switch {
		case err == nil && fi.Mode()&fs.ModeSymlink != 0:
			links++
			if links > maxLinks {
				return "", false, errOutside
			}
			testHook(OpReadlink, next)
			target, err := root.Readlink(next)
			if err != nil {
				return "", false, walkErr(err)
			}
			if target == "" {
				return "", false, errors.New("rootvfs: empty symlink")
			}
			if strings.HasPrefix(target, "/") {
				return "", false, errOutside
			}
			todo = append(strings.Split(target, "/"), todo...)
		case err == nil || errors.Is(err, fs.ErrNotExist):
			done = append(done, c)
		default:
			return "", false, walkErr(err)
		}
	}
	if len(done) == 0 {
		return "", false, errOutside
	}
	rel = strings.Join(done, "/")
	testHook(OpFullPathEnd, rel)
	return m.logical(rel), links > 0, nil
}

// walkErr classifies an error from the root during the walk. os.Root refuses
// a name that leaves it, which happens when the tree changes under the walk,
// and gives ELOOP past its own link limit. Both are outside names. Anything
// else (ENOTDIR, EACCES) is SQLITE_CANTOPEN, as native.
func walkErr(err error) error {
	if leavesRoot(err) || errors.Is(err, syscall.ELOOP) {
		return errOutside
	}
	return err
}
