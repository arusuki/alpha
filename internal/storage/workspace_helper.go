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
)

// The target mount is read-only. Pin each component before reading the next
// one so renames and symlinks cannot redirect a request outside the alias.
func openWorkspaceDirectory(root, path string) (*os.File, error) {
	if (!strings.HasPrefix(root, "/mnt/") && !strings.HasPrefix(root, "/opt/alpha-usage/")) || filepath.Clean(root) != root || !validWorkspacePath(path) {
		return nil, fmt.Errorf("目录路径无效")
	}
	const flags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW
	fd, err := syscall.Open(root, flags, 0)
	if err != nil {
		return nil, err
	}
	if path != "" {
		for _, part := range strings.Split(path, "/") {
			next, err := syscall.Openat(fd, part, flags, 0)
			syscall.Close(fd)
			if err != nil {
				return nil, err
			}
			fd = next
		}
	}
	return os.NewFile(uintptr(fd), filepath.Join(root, path)), nil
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
