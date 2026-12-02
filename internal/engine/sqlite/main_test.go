package sqlite

import (
	"os"
	"testing"

	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs"
	"github.com/anderson-0/qh/internal/engine/sqlite/rootvfs/rootvfstest"
)

// TestMain runs the native helper process when rootvfstest started this
// binary as one. QH_ROOTVFS_TEST_LOCKS=posix runs the tests with the POSIX
// lock scheme where the platform has a better one.
func TestMain(m *testing.M) {
	rootvfstest.HelperMain()
	if os.Getenv("QH_ROOTVFS_TEST_LOCKS") == "posix" {
		rootvfs.SetLockSchemeForTest(true)
	}
	os.Exit(m.Run())
}
