package storage

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func testMonitor(t *testing.T) *indexMonitor {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return &indexMonitor{fd: fd, counted: map[int]bool{}, dirty: map[int]bool{}, byID: map[int]map[*diskWatcher]*watchedDirectory{}, watchLimit: 64}
}

func watchTestDirectory(t *testing.T, m *indexMonitor, root string) int {
	t.Helper()
	wd, err := unix.InotifyAddWatch(m.fd, root, watchMask)
	if err != nil {
		t.Fatal(err)
	}
	m.counted[wd] = true
	return wd
}

func collectTestEvents(t *testing.T, m *indexMonitor, wd int) {
	t.Helper()
	buf := make([]byte, 65536)
	n, err := unix.Read(m.fd, buf)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.collect(buf[:n], map[*diskWatcher]*watchEvents{}); err != nil || !m.dirty[wd] {
		t.Fatal("missing notification", err, m.dirty)
	}
	clear(m.dirty)
}

// A fresh descriptor stays at offset zero when the directory isn't enumerated.
func probeTestDirectory(t *testing.T, m *indexMonitor, root string, wd int, skip []string, view *directoryView, wantWalk bool) tallySample {
	t.Helper()
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	s, err := m.enumerate(t.Context(), dir, wd, skip, view)
	if err != nil || s.Failed {
		t.Fatal(err, s)
	}
	pos, err := unix.Seek(int(dir.Fd()), 0, unix.SEEK_CUR)
	if err != nil || (pos != 0) != wantWalk {
		t.Fatalf("directory offset=%d want walk=%v err=%v", pos, wantWalk, err)
	}
	return s
}

func allocatedBlocks(t *testing.T, paths ...string) int64 {
	t.Helper()
	var total int64
	for _, path := range paths {
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			t.Fatal(err)
		}
		total += st.Blocks * 512
	}
	return total
}

func TestWatchCacheSharesListingsAndRechecksWrites(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "weights")
	if err := os.WriteFile(file, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := testMonitor(t)
	wd := watchTestDirectory(t, m, root)
	first := probeTestDirectory(t, m, root, wd, nil, nil, true)
	if first.Direct != allocatedBlocks(t, root, file) || len(first.Dirs) != 1 {
		t.Fatal(first)
	}
	var buf bytes.Buffer
	m.output = gob.NewEncoder(&buf)
	w := &diskWatcher{indexMonitor: m, root: root}
	d := &watchedDirectory{wd: wd, frontier: map[string]bool{}}
	view := &directoryView{w, d}
	probeTestDirectory(t, m, root, wd, nil, view, false)
	if !d.frontier["data"] {
		t.Fatal("cache lost directory in browser")
	}
	excluded := probeTestDirectory(t, m, root, wd, []string{"data"}, nil, true)
	if len(excluded.Dirs) != 0 {
		t.Fatal("nested source double counted")
	}
	for _, size := range []int{65536, 3, 131072} {
		if err := os.WriteFile(file, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		collectTestEvents(t, m, wd)
		s := probeTestDirectory(t, m, root, wd, nil, nil, false)
		if s.Direct != allocatedBlocks(t, root, file) || s.Dirs["data"] != first.Dirs["data"] {
			t.Fatal(s)
		}
	}
	if err := os.Link(file, filepath.Join(root, "copy")); err != nil {
		t.Fatal(err)
	}
	collectTestEvents(t, m, wd)
	probeTestDirectory(t, m, root, wd, nil, view, true)
	shared := probeTestDirectory(t, m, root, wd, nil, nil, false)
	if len(shared.Links) != 1 || shared.Direct != allocatedBlocks(t, root) {
		t.Fatal(shared)
	}
	if err := os.WriteFile(file, []byte("link"), 0o600); err != nil {
		t.Fatal(err)
	}
	collectTestEvents(t, m, wd)
	shared = probeTestDirectory(t, m, root, wd, nil, nil, true)
	for _, size := range shared.Links {
		if size != allocatedBlocks(t, file) {
			t.Fatal(shared)
		}
	}
	if err := os.Rename(file, filepath.Join(root, "renamed")); err != nil {
		t.Fatal(err)
	}
	collectTestEvents(t, m, wd)
	if m.cache.dirs[wd] != nil {
		t.Fatal("rename retained listing")
	}
	probeTestDirectory(t, m, root, wd, nil, nil, true)
	m.unwatch(wd)
	if m.cache.used != 0 {
		t.Fatal("retained retired watch")
	}
	probeTestDirectory(t, m, root, -1, nil, nil, true)
	probeTestDirectory(t, m, root, -1, nil, nil, true)
}

func TestLargeDirectoryWriterCache(t *testing.T) {
	root := t.TempDir()
	for i := range listingLimit + 1 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprint(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := testMonitor(t)
	wd := watchTestDirectory(t, m, root)
	probeTestDirectory(t, m, root, wd, nil, nil, true)
	if d := m.cache.dirs[wd]; !d.partial || len(d.rows) != 0 {
		t.Fatal("kept all files")
	}
	for i, name := range []string{"0", "1", "0", "1"} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, make([]byte, 8192*(i+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		collectTestEvents(t, m, wd)
		s := probeTestDirectory(t, m, root, wd, nil, nil, i < 2)
		if s.Direct != allocatedBlocks(t, root, filepath.Join(root, "0"), filepath.Join(root, "1")) {
			t.Fatal(s)
		}
	}
	if len(m.cache.dirs[wd].rows) != 2 {
		t.Fatal("hot file set")
	}
}

func createTestProjects(t *testing.T, root string) string {
	t.Helper()
	parent := filepath.Join(root, "alice", "projects")
	for i := range 16 {
		if err := os.MkdirAll(filepath.Join(parent, fmt.Sprintf("exp%d", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return parent
}

func TestSiblingDirectoriesUsePinnedParent(t *testing.T) {
	root := t.TempDir()
	parent := createTestProjects(t, root)
	if err := os.Symlink(root, filepath.Join(parent, "escape")); err != nil {
		t.Fatal(err)
	}
	open := func(path string) (*os.File, error) {
		fd, err := unix.Open(root, directoryFlags, 0)
		if err != nil {
			t.Fatal(err)
		}
		return openBelow(fd, path, path)
	}
	if dir, err := open("alice/projects/escape/alice"); err == nil {
		dir.Close()
		t.Fatal("intermediate symlink followed")
	}
	dir, err := open("alice/projects")
	if err != nil {
		t.Fatal(err)
	}
	batch := tallyReader{alias: "/mnt/test", parent: "alice/projects/", dir: dir}
	defer batch.close()
	for i := range 16 {
		child, err := batch.open(tallyPath{Alias: "/mnt/test", Path: fmt.Sprintf("alice/projects/exp%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		child.Close()
		if batch.dir != dir {
			t.Fatal("reopened parent")
		}
	}
	for _, path := range []string{"alice/projects/escape", "alice/projects/..", "../other"} {
		if child, err := batch.open(tallyPath{Alias: "/mnt/test", Path: path}); err == nil {
			child.Close()
			t.Fatal("unsafe path", path)
		}
	}
}

func TestCacheEvictionAndObservedWriter(t *testing.T) {
	var c directoryCache
	file := diskStat{Name: "result", Kind: "file", Inode: 1, Bytes: 512}
	c.save(0, &cachedDirectory{rows: map[string]diskStat{"result": file}, sample: tallySample{Direct: file.Bytes}})
	for wd := 1; wd < cacheBudget-1; wd++ {
		c.save(wd, &cachedDirectory{})
	}
	c.change(0, unix.IN_MODIFY, "result")
	if c.used != cacheBudget || c.dirs[1] != nil || c.dirs[0] == nil {
		t.Fatal("eviction dropped active writer", c.used)
	}
	file.Bytes = 2048
	c.observed(0, file)
	d := c.dirs[0]
	if len(d.writers) != 0 || d.sample.Direct != 2048 || c.used != cacheBudget-1 {
		t.Fatal("browser stat lost", d)
	}
	file.Inode++
	if d.replace(file) {
		t.Fatal("file replacement mistaken for a write")
	}
	c.change(0, unix.IN_IGNORED, "")
	if c.dirs[0] != nil {
		t.Fatal("lost watch kept listing")
	}
	for i := range writerLimit + 1 {
		c.change(2, unix.IN_CLOSE_WRITE, fmt.Sprint(i))
	}
	if c.dirs[2] != nil {
		t.Fatal("too many writers must invalidate listing")
	}
}
