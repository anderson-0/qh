// Package rootvfs is the SQLite VFS that the SQLite engine uses in server mode
// with --sqlite-root.
//
// Each pool generation holds one os.Root for its workspace directory and
// registers its own VFS, named qhroot-<n>. Every file SQLite opens, checks,
// deletes, locks or syncs for that generation goes through the held root, so
// names that leave the workspace directory are refused. Temporary files go to
// os.TempDir() and never touch the root.
//
// The SQLite structs live in libc memory and carry only integer handles. The
// Go state behind each handle stays in this package's maps, which keep every
// os.Root and os.File reachable. All access to C memory is in abi.go.
//
// Local mode and every other database never use this package.
package rootvfs
