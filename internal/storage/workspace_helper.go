package storage

import (
	"context"
	"encoding/json"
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

func openWorkspaceDirectory(root, path string) (*os.File, error) {
	if (!strings.HasPrefix(root, "/mnt/") && !strings.HasPrefix(root, "/opt/alpha-usage/")) || filepath.Clean(root) != root || !validWorkspacePath(path) {
		return nil, fmt.Errorf("目录路径无效")
	}
	fd, err := unix.Open(root, directoryFlags, 0)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return os.NewFile(uintptr(fd), root), nil
	}
	return openBelow(fd, path, filepath.Join(root, path))
}

// Consume the pinned root. Older kernels or container filters may lack openat2.
func openBelow(fd int, path, label string) (*os.File, error) {
	next, err := unix.Openat2(fd, path, &unix.OpenHow{
		Flags: directoryFlags, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != unix.ENOSYS && err != unix.EPERM {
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
		return watchWorkspace(ctx)
	}
	if len(args) != 4 || args[0] != "list" {
		return fmt.Errorf("需要操作、挂载别名、相对目录和偏移量")
	}
	offset, err := strconv.Atoi(args[3])
	if err != nil || offset < 0 || offset > 1000000 {
		return fmt.Errorf("分页参数无效")
	}
	dir, err := openWorkspaceDirectory(args[1], args[2])
	if err != nil {
		return fmt.Errorf("无法进入目录：%w", err)
	}
	defer dir.Close()
	return listWorkspace(dir, offset, out)
}

func listWorkspace(dir *os.File, offset int, out io.Writer) error {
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
		row := object{"name": name, "kind": "unavailable"}
		var st syscall.Stat_t
		if err := syscall.Lstat(fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name), &st); err == nil {
			row["mtime"] = st.Mtim.Sec
			switch st.Mode & syscall.S_IFMT {
			case syscall.S_IFDIR:
				row["kind"] = "directory"
			case syscall.S_IFREG:
				row["kind"], row["size"], row["allocated"] = "file", st.Size, st.Blocks*512
			case syscall.S_IFLNK:
				row["kind"] = "symlink"
			default:
				row["kind"] = "other"
			}
		}
		rows = append(rows, row)
	}
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return err
	}
	total, used, available := capacity(fs)
	return json.NewEncoder(out).Encode(object{"entries": rows, "more": len(names) > 100, "total": total, "used": used, "available": available})
}
