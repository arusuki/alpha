package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type tallyPath struct {
	Alias, Path string
	Immutable   bool
	Previous    int
	Skip        []string
}
type tallyRequest struct {
	Paths  []tallyPath
	Retire []int
}
type (
	fileKey     struct{ Device, Inode uint64 }
	tallySample struct {
		Watch  int
		Direct int64
		Dirs   map[string]uint64
		Links  map[fileKey]int64
		Failed bool
	}
)

func accountWatchLimit() int {
	data, _ := os.ReadFile("/proc/sys/fs/inotify/max_user_watches")
	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 8192
	}
	return min(limit/4, 16384)
}

func (m *indexMonitor) notifyChanges() error {
	dirty := make([]int, 0, len(m.dirty))
	for wd := range m.dirty {
		dirty = append(dirty, wd)
	}
	clear(m.dirty)
	if err := m.output.Encode(diskBatch{Dirty: dirty}); err != nil {
		return err
	}
	return m.buffer.Flush()
}

func (m *indexMonitor) tally(ctx context.Context, q *tallyRequest) error {
	for _, wd := range q.Retire {
		if !m.counted[wd] {
			continue
		}
		delete(m.counted, wd)
		if len(m.byID[wd]) == 0 {
			m.unwatch(wd)
		}
	}
	if len(q.Paths) == 0 {
		return nil
	}
	var batch tallyReader
	defer batch.close()
	samples := make([]tallySample, 0, len(q.Paths))
	for _, path := range q.Paths {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		samples = append(samples, m.sample(ctx, &batch, path))
	}
	if err := m.output.Encode(diskBatch{Tally: samples}); err != nil {
		return err
	}
	return m.buffer.Flush()
}

// Keep one parent pinned only while sampling adjacent siblings in this batch.
type tallyReader struct {
	alias, parent string
	dir           *os.File
}

func (b *tallyReader) close() {
	if b.dir != nil {
		b.dir.Close()
		b.dir = nil
	}
}

func (b *tallyReader) open(p tallyPath) (*os.File, error) {
	if !validWorkspacePath(p.Path) {
		return nil, unix.EINVAL
	}
	if b.alias != p.Alias {
		b.close()
		var fs unix.Statfs_t
		if unix.Statfs(p.Alias, &fs) != nil || fs.Flags&unix.ST_RDONLY == 0 {
			return nil, unix.EACCES
		}
		b.alias = p.Alias
	}
	if p.Path == "" {
		return openWorkspaceDirectory(p.Alias, "")
	}
	parent, name := filepath.Split(p.Path)
	if b.dir == nil || b.parent != parent {
		b.close()
		dir, err := openWorkspaceDirectory(p.Alias, strings.TrimSuffix(parent, "/"))
		if err != nil {
			return nil, err
		}
		b.dir, b.parent = dir, parent
	}
	fd, err := unix.Openat(int(b.dir.Fd()), name, directoryFlags, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (m *indexMonitor) watchPhysical(p tallyPath, name string, mask uint32) int {
	if len(m.counted) >= m.watchLimit && !m.counted[p.Previous] && !m.visible(p) {
		return -1
	}
	wd, err := unix.InotifyAddWatch(m.fd, name, mask)
	if err != nil {
		return -1
	}
	m.counted[wd] = true
	return wd
}

func (s *tallySample) include(e diskStat) {
	switch {
	case e.Failed:
		s.Failed = true
	case e.Kind == "directory":
		if s.Dirs == nil {
			s.Dirs = map[string]uint64{}
		}
		s.Dirs[e.Name] = e.Inode
	case e.Linked:
		if s.Links == nil {
			s.Links = map[fileKey]int64{}
		}
		s.Links[fileKey{e.Device, e.Inode}] = e.Bytes
	default:
		s.Direct += e.Bytes
	}
}

func (m *indexMonitor) sample(ctx context.Context, batch *tallyReader, path tallyPath) tallySample {
	dir, err := batch.open(path)
	if err != nil {
		s := tallySample{Watch: -1, Failed: true}
		if path.Path == "" && err == unix.ENOTDIR {
			var st unix.Stat_t
			if unix.Lstat(path.Alias, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
				s.Watch = m.watchPhysical(path, path.Alias, watchMask&^unix.IN_ONLYDIR)
				s.include(entryStat("", &st))
				s.Failed = false
			}
		}
		return s
	}
	defer dir.Close()
	wd := -2
	if !path.Immutable {
		wd = m.watchPhysical(path, fmt.Sprintf("/proc/self/fd/%d", dir.Fd()), watchMask)
	}
	s, err := m.enumerate(ctx, dir, wd, path.Skip, nil)
	if err != nil {
		s.Failed = true
	}
	return s
}

func (m *indexMonitor) visible(p tallyPath) bool {
	w := m.roots[p.Alias]
	if w == nil {
		return false
	}
	d := w.rootDir
	if p.Path != "" {
		for name := range strings.SplitSeq(p.Path, "/") {
			d = d.dirs[name]
			if d == nil {
				return false
			}
		}
	}
	return d.wd >= 0
}
