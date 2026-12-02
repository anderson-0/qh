//go:build !(linux || darwin)

package rootvfstest

import "errors"

// fdPath is not available on this platform yet.
func fdPath(uintptr) (string, error) {
	return "", errors.New("rootvfstest: descriptor paths are not supported on this platform")
}
