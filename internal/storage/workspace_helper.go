package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW

var errChildGone = errors.New("目录已移除")

// Physical scans receive byte strings straight from readdir. Browser
// requests stay restricted to UTF-8 paths and visible container sources.
func (p tallyPath) valid() bool {
	if filepath.Clean(p.Alias) != p.Alias || strings.ContainsRune(p.Alias, 0) {
		return false
	}
	visible := strings.HasPrefix(p.Alias, "/mnt/")
	if p.Details {
		return visible && validWorkspacePath(p.Path)
	}
	return (visible || strings.HasPrefix(p.Alias, "/opt/alpha-usage/")) && validRelativePath(p.Path)
}

func (p tallyPath) openDirectory() (*os.File, error) {
	fd, err := unix.Open(p.Alias, directoryFlags, 0)
	if err != nil {
		return nil, err
	}
	if p.Path == "" {
		return os.NewFile(uintptr(fd), p.Alias), nil
	}
	dir, err := openBelow(fd, p.Path, p.Alias)
	if err == unix.ENOENT {
		return nil, errChildGone
	}
	return dir, err
}

// Consume the pinned root. Older kernels or container filters may lack openat2.
func openBelow(fd int, path, label string) (*os.File, error) {
	next, err := unix.Openat2(fd, path, &unix.OpenHow{
		Flags: directoryFlags, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != unix.ENOSYS && err != unix.EPERM && err != unix.ENAMETOOLONG {
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(next), label), nil
	}
	for part := range strings.SplitSeq(path, "/") {
		next, err = unix.Openat(fd, part, directoryFlags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), label), nil
}

// WorkspaceHelper runs inside the resource-limited operations container.
func WorkspaceHelper(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "index" {
		return surveyWorkspace(ctx)
	}
	if len(args) != 4 || args[0] != "list" {
		return fmt.Errorf("需要操作、挂载别名、相对目录和偏移量")
	}
	offset, err := strconv.Atoi(args[3])
	if err != nil || offset < 0 || offset > 1000000 {
		return fmt.Errorf("分页参数无效")
	}
	p := tallyPath{Alias: args[1], Path: args[2], Details: true}
	if !p.valid() {
		return fmt.Errorf("目录路径无效")
	}
	dir, err := p.openDirectory()
	if err != nil {
		return fmt.Errorf("无法进入目录：%w", err)
	}
	defer dir.Close()
	return listWorkspace(dir, p.Path, offset, out)
}

func listWorkspace(dir *os.File, path string, offset int, out io.Writer) error {
	for offset > 0 {
		names, err := dir.Readdirnames(min(offset, 512))
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		offset -= len(names)
	}
	names, err := dir.Readdirnames(101)
	if err != nil && err != io.EOF {
		return err
	}
	rows := []object{}
	for _, name := range names[:min(100, len(names))] {
		row := object{}
		kind := "unavailable"
		var st syscall.Stat_t
		if err := syscall.Lstat(fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name), &st); err == nil {
			row["mtime"] = st.Mtim.Sec
			switch st.Mode & syscall.S_IFMT {
			case syscall.S_IFDIR:
				kind = "directory"
			case syscall.S_IFREG:
				kind, row["allocated"] = "file", st.Blocks*512
			case syscall.S_IFLNK:
				kind = "symlink"
			default:
				kind = "other"
			}
		}
		row["name"], row["kind"] = browserName(path, name, kind)
		rows = append(rows, row)
	}
	return json.NewEncoder(out).Encode(object{"entries": rows, "more": len(names) > 100})
}
