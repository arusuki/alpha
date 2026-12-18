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
	"time"
)

// The target mount is read-only. Pin each component before reading the next
// one so renames and symlinks cannot redirect a request outside the alias.
func openWorkspaceDirectory(root, path string) (*os.File, error) {
	if !strings.HasPrefix(root, "/mnt/") || filepath.Clean(root) != root || !validWorkspacePath(path) {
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
	if len(args) != 4 {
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
	switch args[0] {
	case "list":
		return listWorkspace(dir, offset, out)
	case "measure":
		return measureWorkspace(ctx, dir, out)
	default:
		return fmt.Errorf("运维操作无效")
	}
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
	block := fs.Frsize
	if block == 0 {
		block = fs.Bsize
	}
	return json.NewEncoder(out).Encode(object{"entries": rows, "more": len(names) > 100, "total": fs.Blocks * uint64(block), "used": (fs.Blocks - fs.Bfree) * uint64(block), "available": fs.Bavail * uint64(block)})
}

func measureWorkspace(ctx context.Context, dir *os.File, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	c := defaultConfig()
	c.MaxDepth, c.MaxNodes = 1, 4096
	scanner := newScanner(c, []MountInfo{})
	scanner.RequireReadOnly = true
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	root, err := scanner.walk(ctx, fmt.Sprintf("/proc/self/fd/%d/.", dir.Fd()), ticker.C)
	if err != nil {
		return err
	}
	if root.Reason != "" {
		return fmt.Errorf("读取目录失败：%s", root.Reason)
	}
	entries := []object{}
	for _, n := range root.Children {
		entries = append(entries, object{"name": n.Name, "kind": n.Kind, "allocated": n.Allocated, "errors": n.Errors})
	}
	return json.NewEncoder(out).Encode(object{"allocated": root.Allocated, "entries": entries, "errors": root.Errors, "visited": scanner.Visited})
}
