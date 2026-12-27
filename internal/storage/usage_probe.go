package storage

import (
	"errors"
	"io"
	"slices"

	"golang.org/x/sys/unix"
)

const scanNames = 128

type scanIssue uint8

const (
	scanOK scanIssue = iota
	scanGone
	scanMount
	scanAccess
	scanPath
	scanRead
)

var scanReasons = [...]string{scanMount: "mount", scanAccess: "access", scanPath: "path", scanRead: "read"}

func scanFailure(err error, fallback scanIssue) scanIssue {
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return scanAccess
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ENAMETOOLONG), errors.Is(err, unix.EXDEV), errors.Is(err, unix.EINVAL):
		return scanPath
	default:
		return fallback
	}
}

type tallyPath struct {
	Alias, Path     string
	Expected        *fileKey
	Slot            int
	Resume, Details bool
	Skip            []string
}

type (
	fileKey     struct{ Device, Inode uint64 }
	tallySample struct {
		Direct  int64
		Seen    int
		Dirs    map[string]uint64
		Links   map[fileKey]int64
		Inode   uint64
		Issue   scanIssue
		More    bool
		Entries []diskStat
	}
)

func (s *tallySample) include(st *unix.Stat_t) {
	bytes := st.Blocks * 512
	if st.Nlink <= 1 {
		s.Direct += bytes
		return
	}
	if s.Links == nil {
		s.Links = map[fileKey]int64{}
	}
	s.Links[fileKey{st.Dev, st.Ino}] = bytes
}

func entryKind(st *unix.Stat_t) string {
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return "directory"
	case unix.S_IFREG:
		return "file"
	case unix.S_IFLNK:
		return "symlink"
	}
	return "other"
}

func (s *tallySample) entry(name string, st *unix.Stat_t, details bool) {
	if details {
		s.Entries = append(s.Entries, diskStat{Name: name, Kind: entryKind(st), Device: st.Dev, Inode: st.Ino, Bytes: st.Blocks * 512, Modified: st.Mtim.Sec})
	} else if name == "." {
		s.Inode = st.Ino
		s.Direct = st.Blocks * 512
	} else if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		if s.Dirs == nil {
			s.Dirs = map[string]uint64{}
		}
		s.Dirs[name] = st.Ino
	} else {
		s.include(st)
	}
}

// A detached bind can still be opened even though its directory no
// longer has a name. Only retire children when their mount is still live.
func (p tallyPath) missing() scanIssue {
	if p.Path == "" {
		return scanMount
	}
	var root unix.Stat_t
	if err := unix.Lstat(p.Alias, &root); err != nil {
		return scanFailure(err, scanMount)
	}
	if root.Nlink == 0 || root.Mode&unix.S_IFMT != unix.S_IFDIR {
		return scanMount
	}
	return scanGone
}

func (p tallyPath) identity(st *unix.Stat_t) scanIssue {
	if st.Nlink == 0 {
		return p.missing()
	}
	if p.Expected != nil && (st.Dev != p.Expected.Device || st.Ino != p.Expected.Inode) {
		return scanMount
	}
	return scanOK
}

func (s *tallySample) openFailure(p tallyPath, err error) {
	if err == errChildGone {
		s.Issue = p.missing()
		return
	}
	if !p.Details && p.Path == "" && err == unix.ENOTDIR {
		var st unix.Stat_t
		if err := unix.Lstat(p.Alias, &st); err != nil {
			s.Issue = scanFailure(err, scanMount)
			return
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			s.Issue = p.identity(&st)
			if s.Issue == scanOK {
				s.include(&st)
			}
			return
		}
	}
	if p.Path == "" || err == unix.ENOENT {
		s.Issue = scanFailure(err, scanMount)
	} else {
		s.Issue = scanFailure(err, scanRead)
	}
}

func (p tallyPath) checkDir(fd int, st *unix.Stat_t) scanIssue {
	if err := unix.Fstat(fd, st); err != nil {
		return scanFailure(err, scanRead)
	}
	return p.identity(st)
}

func (m *indexMonitor) open(p tallyPath, s *tallySample) {
	if !p.valid() {
		s.Issue = scanPath
		return
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(p.Alias, &fs); err != nil || fs.Flags&unix.ST_RDONLY == 0 {
		s.Issue = scanFailure(err, scanMount)
		return
	}
	dir, err := p.openDirectory()
	if err != nil {
		s.openFailure(p, err)
		return
	}
	var st unix.Stat_t
	s.Issue = p.checkDir(int(dir.Fd()), &st)
	if s.Issue != scanOK {
		dir.Close()
		return
	}
	m.dirs[p.Slot] = dir
	s.entry(".", &st, p.Details)
}

func (m *indexMonitor) sample(p tallyPath) tallySample {
	var s tallySample
	if !p.Resume {
		m.open(p, &s)
	}
	dir := m.dirs[p.Slot]
	if dir == nil {
		return s
	}
	names, err := dir.Readdirnames(scanNames)
	s.Seen = len(names)
	s.More = err == nil && len(names) == scanNames
	if !s.More {
		defer dir.Close()
		m.dirs[p.Slot] = nil
	}
	fd := int(dir.Fd())
	// A wide listing can outlive its directory while the cursor is parked.
	if !s.More && (p.Resume || errors.Is(err, unix.ENOENT)) {
		s.Issue = p.checkDir(fd, &unix.Stat_t{})
		if s.Issue != scanOK {
			return s
		}
	}
	if err != nil && err != io.EOF {
		s.Issue = scanFailure(err, scanRead)
		return s
	}
	for _, name := range names {
		if slices.Contains(p.Skip, name) {
			continue
		}
		var st unix.Stat_t
		if err = unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if err != unix.ENOENT {
				s.Issue = scanFailure(err, scanRead)
			}
			continue
		}
		s.entry(name, &st, p.Details)
	}
	return s
}
