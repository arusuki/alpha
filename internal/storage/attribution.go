package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const attributionConfig = "capacity-attribution.json"

// Keys are either absolute host paths or complete Docker IDs. These are
// accounting hints only. They never enter the container ownership store.
type attributionRules map[string]sourceGroup

func readAttribution(dir string) (attributionRules, error) {
	f, err := os.Open(filepath.Join(dir, attributionConfig))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const size = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil {
		return nil, err
	}
	var rows []json.RawMessage
	if len(raw) > size || !utf8.Valid(raw) || json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil, fmt.Errorf("%s 需为不超过 1 MiB 的 JSON 数组", attributionConfig)
	}
	rules := make(attributionRules, len(rows))
	for i, row := range rows {
		key, group, err := attributionRule(row)
		if err != nil {
			return nil, fmt.Errorf("%s 第 %d 项无效：%w", attributionConfig, i+1, err)
		}
		if _, exists := rules[key]; exists {
			return nil, fmt.Errorf("%s 第 %d 项来源重复", attributionConfig, i+1)
		}
		rules[key] = group
	}
	return rules, nil
}

func attributionRule(raw []byte) (string, sourceGroup, error) {
	var key string
	var group sourceGroup
	invalid := fmt.Errorf("需指定一项来源（path 或 container）和一项归属（owner、group 或 host），不允许重复")
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, _ := d.Token(); token != json.Delim('{') {
		return "", group, invalid
	}
	for d.More() {
		field, _ := d.Token()
		var value string
		if d.Decode(&value) != nil || value == "" || value != strings.TrimSpace(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return "", group, fmt.Errorf("字段值应为非空字符串，不能含控制字符或首尾空格")
		}
		switch field {
		case "path":
			if key != "" || !validMountSource(value) || len(value) > 4096 {
				return "", group, fmt.Errorf("path 需为唯一的本地非系统绝对路径")
			}
			key = value
		case "container":
			if key != "" || !containerPattern.MatchString(value) {
				return "", group, fmt.Errorf("container 需为唯一的完整容器 ID")
			}
			key = value
		case "owner", "group", "host":
			if group.name != "" || strings.Contains(value, "/") || utf8.RuneCountInString(value) > 100 {
				return "", group, invalid
			}
			group = sourceGroup{field.(string), value}
		default:
			return "", group, invalid
		}
	}
	if key == "" || group.name == "" {
		return "", group, invalid
	}
	return key, group, nil
}

// A bind alias of a different tree (including a merged overlay) must
// not be charged to the device containing its mount point.
func hostObject(path, mount string) (fileKey, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fileKey{}, err
	}
	if resolved != path {
		return fileKey{}, unix.ELOOP
	}
	var st, root unix.Statx_t
	const mask = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_MNT_ID
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, mask, &st); err != nil {
		return fileKey{}, err
	}
	if st.Mask&unix.STATX_INO == 0 || st.Ino == 0 {
		return fileKey{}, fmt.Errorf("无法核实宿主来源的 inode")
	}
	if mode := st.Mode & unix.S_IFMT; mode != unix.S_IFDIR && mode != unix.S_IFREG {
		return fileKey{}, unix.ENOTDIR
	}
	if err := unix.Statx(unix.AT_FDCWD, mount, unix.AT_SYMLINK_NOFOLLOW, mask, &root); err != nil {
		return fileKey{}, err
	}
	if st.Dev_major != root.Dev_major || st.Dev_minor != root.Dev_minor || st.Mnt_id != root.Mnt_id {
		return fileKey{}, fmt.Errorf("不属于本地分区或为重复挂载")
	}
	return fileKey{unix.Mkdev(st.Dev_major, st.Dev_minor), st.Ino}, nil
}
