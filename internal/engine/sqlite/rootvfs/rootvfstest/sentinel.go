package rootvfstest

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// Site is one directory that holds sentinels.
type Site struct {
	Dir       string
	Existing  string // a regular file with content
	Missing   string // a name that does not exist
	Directory string // a directory that holds one regular file
}

// Sentinels records the state of directories that a test must leave
// untouched, such as a sibling workspace and a directory outside the root.
type Sentinels struct {
	Sites []Site
	snaps map[string]map[string]entry // Dir -> relative path -> state
}

// entry is the recorded state of one path.
type entry struct {
	mode    fs.FileMode
	size    int64
	modTime time.Time
	sum     [sha256.Size]byte // regular files
	target  string            // symbolic links
}

// sentinelTime is the modification time given to every planted path, so that
// any later write shows as a change even within one clock tick.
var sentinelTime = time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)

// PlantSentinels creates each directory if needed and plants in it an existing
// file, a missing name and an existing directory. It then records the state of
// each directory's whole tree. A directory must not contain the database
// under test: Check compares the whole tree.
func PlantSentinels(t testing.TB, dirs ...string) *Sentinels {
	t.Helper()
	s := &Sentinels{snaps: map[string]map[string]entry{}}
	for _, dir := range dirs {
		site := Site{
			Dir:       dir,
			Existing:  filepath.Join(dir, "exist.db"),
			Missing:   filepath.Join(dir, "missing.db"),
			Directory: filepath.Join(dir, "existdir"),
		}
		inner := filepath.Join(site.Directory, "inner.db")
		if err := os.MkdirAll(site.Directory, 0o755); err != nil {
			t.Fatalf("rootvfstest: plant sentinels: %v", err)
		}
		for _, f := range []string{site.Existing, inner} {
			if err := os.WriteFile(f, []byte("sentinel "+filepath.Base(f)+"\n"), 0o644); err != nil {
				t.Fatalf("rootvfstest: plant sentinels: %v", err)
			}
		}
		if err := os.Remove(site.Missing); err != nil && !os.IsNotExist(err) {
			t.Fatalf("rootvfstest: plant sentinels: %v", err)
		}
		// Children first, so that the directories keep the planted time.
		for _, p := range []string{site.Existing, inner, site.Directory, dir} {
			if err := os.Chtimes(p, sentinelTime, sentinelTime); err != nil {
				t.Fatalf("rootvfstest: plant sentinels: %v", err)
			}
		}
		snap, err := snapshot(dir)
		if err != nil {
			t.Fatalf("rootvfstest: plant sentinels: %v", err)
		}
		s.Sites = append(s.Sites, site)
		s.snaps[dir] = snap
	}
	return s
}

// Check fails t if any sentinel directory changed since it was planted: a
// path added or removed, or a change of type, permissions, size,
// modification time, content or link target.
func (s *Sentinels) Check(t testing.TB) {
	t.Helper()
	for _, site := range s.Sites {
		now, err := snapshot(site.Dir)
		if err != nil {
			t.Errorf("sentinels in %s: %v", site.Dir, err)
			continue
		}
		if diffs := diff(s.snaps[site.Dir], now); len(diffs) > 0 {
			t.Errorf("sentinels in %s changed:\n\t%s", site.Dir, strings.Join(diffs, "\n\t"))
		}
	}
}

// snapshot records the state of every path under dir, without following
// symbolic links. The key "." is dir itself.
func snapshot(dir string) (map[string]entry, error) {
	snap := map[string]entry{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		e := entry{mode: info.Mode(), size: info.Size(), modTime: info.ModTime()}
		switch {
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			e.sum = sha256.Sum256(b)
		case info.Mode()&fs.ModeSymlink != 0:
			if e.target, err = os.Readlink(p); err != nil {
				return err
			}
		}
		if info.IsDir() {
			e.size = 0 // directory sizes vary with the file system's bookkeeping
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		snap[rel] = e
		return nil
	})
	return snap, err
}

// diff describes the differences between two snapshots, sorted by path.
func diff(was, now map[string]entry) []string {
	var out []string
	for p, a := range was {
		b, ok := now[p]
		switch {
		case !ok:
			out = append(out, "removed "+p)
		case a.mode != b.mode:
			out = append(out, fmt.Sprintf("mode of %s: %v, was %v", p, b.mode, a.mode))
		case a.size != b.size:
			out = append(out, fmt.Sprintf("size of %s: %d, was %d", p, b.size, a.size))
		case !bytes.Equal(a.sum[:], b.sum[:]):
			out = append(out, "content of "+p)
		case a.target != b.target:
			out = append(out, fmt.Sprintf("target of %s: %q, was %q", p, b.target, a.target))
		case !a.modTime.Equal(b.modTime):
			out = append(out, fmt.Sprintf("modification time of %s: %v, was %v", p, b.modTime, a.modTime))
		}
	}
	for p := range now {
		if _, ok := was[p]; !ok {
			out = append(out, "added "+p)
		}
	}
	sort.Strings(out)
	return out
}
