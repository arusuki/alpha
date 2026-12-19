package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

const watchMask = unix.IN_ONLYDIR | unix.IN_EXCL_UNLINK | unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF

type watchedDirectory struct {
	path     string
	ino      uint64
	wd       int
	dirs     map[string]*watchedDirectory
	frontier map[string]bool
	expanded bool
}
type diskWatcher struct {
	root string
	*indexMonitor
	missed  int
	rootDir *watchedDirectory
}

func statEntry(fd int, name string) diskStat {
	var st unix.Stat_t
	err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return diskStat{Name: name}
	}
	if err != nil {
		return diskStat{Name: name, Kind: "unavailable", Failed: true}
	}
	return entryStat(name, &st)
}

func entryStat(name string, st *unix.Stat_t) diskStat {
	s := diskStat{Name: name, Inode: st.Ino, Bytes: st.Blocks * 512, Modified: st.Mtim.Sec}
	if st.Nlink > 1 && st.Mode&unix.S_IFMT != unix.S_IFDIR {
		s.Linked, s.Device = true, st.Dev
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		s.Kind = "directory"
	case unix.S_IFREG:
		s.Kind = "file"
	case unix.S_IFLNK:
		s.Kind = "symlink"
	default:
		s.Kind = "other"
	}
	return s
}

// Install each watch before enumeration. Events generated during traversal
// stay queued and are reconciled against the current names after the walk.
func (w *diskWatcher) add(dir *os.File, path string, ino uint64) *watchedDirectory {
	d := &watchedDirectory{path: path, ino: ino, dirs: map[string]*watchedDirectory{}, frontier: map[string]bool{}}
	wd, err := unix.InotifyAddWatch(w.fd, fmt.Sprintf("/proc/self/fd/%d", dir.Fd()), watchMask)
	if err != nil {
		d.wd = -1
		w.missed++
		return d
	}
	d.wd = wd
	if w.byID[wd] == nil {
		w.byID[wd] = map[*diskWatcher]*watchedDirectory{}
	}
	w.byID[wd][w] = d
	return d
}

func (w *diskWatcher) remove(d *watchedDirectory) {
	for _, child := range d.dirs {
		w.remove(child)
	}
	if d.wd < 0 {
		w.missed--
		return
	}
	owners := w.byID[d.wd]
	if owners[w] == d {
		delete(owners, w)
	}
	if len(owners) == 0 {
		delete(w.byID, d.wd)
		if !w.counted[d.wd] {
			w.unwatch(d.wd)
		}
	}
}

func (m *indexMonitor) unwatch(wd int) {
	m.cache.drop(wd)
	_, _ = unix.InotifyRmWatch(m.fd, uint32(wd))
}

func (w *diskWatcher) walk(ctx context.Context, dir *os.File, d *watchedDirectory) error {
	_, err := w.enumerate(ctx, dir, d.wd, nil, &directoryView{w, d})
	if err != nil {
		return err
	}
	return w.emit(diskBatch{Directory: d.path, Complete: true})
}

func (w *diskWatcher) publishEntries(d *watchedDirectory, entries []diskStat) error {
	for _, s := range entries {
		name := s.Name
		if old := d.dirs[name]; old != nil && (s.Kind != "directory" || old.ino != s.Inode) {
			w.remove(old)
			delete(d.dirs, name)
		}
		if s.Kind == "directory" && name != "." && d.dirs[name] == nil {
			d.frontier[name] = true
		} else {
			delete(d.frontier, name)
		}
	}
	return w.emit(diskBatch{Directory: d.path, Entries: entries})
}

func (w *diskWatcher) descend(ctx context.Context, parent *watchedDirectory, fd int, s diskStat) error {
	delete(parent.frontier, s.Name)
	next, err := unix.Openat(fd, s.Name, directoryFlags, 0)
	if err != nil {
		s.Failed = true
		return w.emit(diskBatch{Directory: parent.path, Entries: []diskStat{s}})
	}
	dir := os.NewFile(uintptr(next), s.Name)
	defer dir.Close()
	child := w.add(dir, filepath.Join(parent.path, s.Name), s.Inode)
	parent.dirs[s.Name] = child
	return w.walk(ctx, dir, child)
}

var errEventsLost = errors.New("文件变化通知队列溢出")

type changes map[*watchedDirectory]map[string]bool

type moveOrigin struct {
	parent *watchedDirectory
	name   string
}

func (d *watchedDirectory) relocate(path string) {
	d.path = path
	for name, child := range d.dirs {
		child.relocate(filepath.Join(path, name))
	}
}

func (w *diskWatcher) moved(from moveOrigin, to *watchedDirectory, name string) error {
	if from.parent == nil {
		return nil
	}
	d := from.parent.dirs[from.name]
	if d == nil {
		return nil
	}
	delete(from.parent.dirs, from.name)
	if replaced := to.dirs[name]; replaced != nil {
		w.remove(replaced)
	}
	old := d.path
	d.relocate(filepath.Join(to.path, name))
	to.dirs[name] = d
	return w.emit(diskBatch{MoveFrom: old, MoveTo: d.path})
}

type watchEvents struct {
	dirty changes
	moves map[uint32]moveOrigin
}

func (m *indexMonitor) collect(buf []byte, events map[*diskWatcher]*watchEvents) error {
	for len(buf) >= unix.SizeofInotifyEvent {
		wd := int(int32(binary.NativeEndian.Uint32(buf)))
		mask := binary.NativeEndian.Uint32(buf[4:])
		cookie := binary.NativeEndian.Uint32(buf[8:])
		size := int(binary.NativeEndian.Uint32(buf[12:]))
		end := unix.SizeofInotifyEvent + size
		if mask&(unix.IN_Q_OVERFLOW|unix.IN_UNMOUNT) != 0 || end > len(buf) {
			return errEventsLost
		}
		name := unix.ByteSliceToString(buf[unix.SizeofInotifyEvent:end])
		buf = buf[end:]
		if m.counted[wd] || len(m.byID[wd]) > 0 {
			m.cache.change(wd, mask, name)
		}
		if m.counted[wd] {
			m.dirty[wd] = true
		}
		if mask&unix.IN_IGNORED != 0 {
			delete(m.counted, wd)
			delete(m.byID, wd)
			continue
		}
		for w, d := range m.byID[wd] {
			if events[w] == nil {
				events[w] = &watchEvents{changes{}, map[uint32]moveOrigin{}}
			}
			if err := w.record(events[w], d, mask, cookie, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *diskWatcher) record(events *watchEvents, d *watchedDirectory, mask, cookie uint32, name string) error {
	if name == "" && d.path == "" && mask&(unix.IN_MOVE_SELF|unix.IN_DELETE_SELF) != 0 {
		return fmt.Errorf("挂载已变化")
	}
	if mask&unix.IN_MOVED_FROM != 0 && mask&unix.IN_ISDIR != 0 {
		events.moves[cookie] = moveOrigin{d, name}
	}
	if mask&unix.IN_MOVED_TO != 0 && mask&unix.IN_ISDIR != 0 {
		if err := w.moved(events.moves[cookie], d, name); err != nil {
			return err
		}
	}
	if events.dirty[d] == nil {
		events.dirty[d] = map[string]bool{".": true}
	}
	if name != "" {
		events.dirty[d][name] = true
	}
	return nil
}

func (w *diskWatcher) reconcile(ctx context.Context, dirty changes) error {
	for d, names := range dirty {
		if w.byID[d.wd][w] != d {
			continue
		}
		dir, err := openWorkspaceDirectory(w.root, d.path)
		if err != nil {
			continue
		}
		fd := int(dir.Fd())
		if self := statEntry(fd, "."); self.Inode == d.ino {
			list := make([]string, 0, len(names))
			entries := []diskStat{self}
			for name := range names {
				if name == "." {
					continue
				}
				e := statEntry(fd, name)
				w.cache.observed(d.wd, e)
				entries = append(entries, e)
				list = append(list, name)
			}
			err = w.publishEntries(d, entries)
			if err == nil && d.expanded {
				err = w.expandNew(ctx, d, fd, list)
			}
		}
		dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Only enumerate the requested directory and one level of immediate children.
// Subsequent requests reuse every directory already under observation.
const expandLimit = 64

func (w *diskWatcher) expand(ctx context.Context, path string, children bool) error {
	d := w.rootDir
	if path != "" {
		for part := range strings.SplitSeq(path, "/") {
			if d.dirs[part] == nil {
				if err := w.openChild(ctx, d, part); err != nil {
					return err
				}
			}
			d = d.dirs[part]
			if d == nil {
				return nil
			}
		}
	}
	if children {
		return w.children(ctx, d)
	}
	return nil
}

func (w *diskWatcher) openChild(ctx context.Context, d *watchedDirectory, name string) error {
	dir, err := openWorkspaceDirectory(w.root, d.path)
	if err != nil {
		return nil
	}
	defer dir.Close()
	fd := int(dir.Fd())
	s := statEntry(fd, name)
	if s.Kind != "directory" {
		return nil
	}
	if err = w.emit(diskBatch{Directory: d.path, Entries: []diskStat{s}}); err != nil {
		return err
	}
	return w.descend(ctx, d, fd, s)
}

func (w *diskWatcher) children(ctx context.Context, d *watchedDirectory) error {
	d.expanded = true
	if len(d.frontier) == 0 {
		return nil
	}
	dir, err := openWorkspaceDirectory(w.root, d.path)
	if err != nil {
		return nil
	}
	defer dir.Close()
	names := make([]string, 0, len(d.frontier))
	for name := range d.frontier {
		names = append(names, name)
	}
	slices.Sort(names)
	return w.expandNew(ctx, d, int(dir.Fd()), names)
}

func (w *diskWatcher) expandNew(ctx context.Context, d *watchedDirectory, fd int, names []string) error {
	budget := expandLimit
	for _, name := range names {
		if !d.frontier[name] {
			continue
		}
		s := statEntry(fd, name)
		if s.Kind != "directory" {
			continue
		}
		if err := w.descend(ctx, d, fd, s); err != nil {
			return err
		}
		budget--
		if budget == 0 {
			break
		}
	}
	return nil
}

func (w *diskWatcher) commit(response string) error {
	var fs unix.Statfs_t
	if err := unix.Statfs(w.root, &fs); err != nil {
		return err
	}
	if err := w.emit(diskBatch{Commit: true, Missed: w.missed, Response: response, Available: fs.Bavail * uint64(fs.Bsize)}); err != nil {
		return err
	}
	return w.buffer.Flush()
}

func (w *diskWatcher) start(ctx context.Context, restore []string) error {
	var fs unix.Statfs_t
	if err := unix.Statfs(w.root, &fs); err != nil || fs.Flags&unix.ST_RDONLY == 0 {
		return fmt.Errorf("需要只读挂载")
	}
	root, err := openWorkspaceDirectory(w.root, "")
	if err != nil {
		return err
	}
	defer root.Close()
	w.rootDir = w.add(root, "", statEntry(int(root.Fd()), ".").Inode)
	if err = w.walk(ctx, root, w.rootDir); err != nil {
		return err
	}
	if err = w.expand(ctx, "", true); err != nil {
		return err
	}
	for _, path := range restore {
		if !validWorkspacePath(path) {
			return fmt.Errorf("无效的恢复目录")
		}
		if err = w.expand(ctx, path, false); err != nil {
			return err
		}
	}
	return nil
}
