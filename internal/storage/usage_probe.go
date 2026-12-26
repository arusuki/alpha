package storage

import (
	"io"
	"slices"

	"golang.org/x/sys/unix"
)

const scanNames = 128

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
		Direct       int64
		Seen         int
		Dirs         map[string]uint64
		Links        map[fileKey]int64
		Failed, More bool
		Entries      []diskStat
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

func (s *tallySample) entry(name string, st *unix.Stat_t, details bool) {
	if details {
		kind := "other"
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			kind = "directory"
		case unix.S_IFREG:
			kind = "file"
		case unix.S_IFLNK:
			kind = "symlink"
		}
		s.Entries = append(s.Entries, diskStat{Name: name, Kind: kind, Device: st.Dev, Inode: st.Ino, Bytes: st.Blocks * 512, Modified: st.Mtim.Sec})
	} else if name == "." {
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

func (m *indexMonitor) open(p tallyPath, s *tallySample) {
	var fs unix.Statfs_t
	if unix.Statfs(p.Alias, &fs) != nil || fs.Flags&unix.ST_RDONLY == 0 {
		s.Failed = true
		return
	}
	var st unix.Stat_t
	if p.Expected != nil && (unix.Lstat(p.Alias, &st) != nil || st.Dev != p.Expected.Device || st.Ino != p.Expected.Inode) {
		s.Failed = true
		return
	}
	dir, err := openWorkspaceDirectory(p.Alias, p.Path)
	if err != nil {
		if !p.Details && p.Path == "" && err == unix.ENOTDIR && unix.Lstat(p.Alias, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink > 0 {
			s.include(&st)
			return
		}
		s.Failed = true
		return
	}
	if unix.Fstat(int(dir.Fd()), &st) != nil || st.Nlink == 0 {
		dir.Close()
		s.Failed = true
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
	if err != nil && err != io.EOF {
		s.Failed = true
		return s
	}
	fd := int(dir.Fd())
	for _, name := range names {
		if slices.Contains(p.Skip, name) {
			continue
		}
		var st unix.Stat_t
		if err = unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if err != unix.ENOENT {
				s.Failed = true
			}
			continue
		}
		s.entry(name, &st, p.Details)
	}
	return s
}
