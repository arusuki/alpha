package storage

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"project-alpha/internal/fsutil"
)

func inspectDirectory(ctx context.Context, request helperRequest, progress func(object) error) (*physicalScan, error) {
	if len(request.Paths) != 1 {
		return nil, fmt.Errorf("请指定一个检查目录")
	}
	path := request.Paths[0]
	checked, err := validateDetailPath(path, request.Config, "")
	if err != nil {
		return nil, err
	}
	if checked != path {
		return nil, fmt.Errorf("目录路径已改变，请重新扫描：%s", path)
	}
	request.Version = 1
	request.StrictPaths = true
	request.Mounts = mountTable()
	result, err := collectRequest(ctx, request, progress)
	if err != nil {
		return nil, err
	}
	if result == nil || result.Tree == nil || result.Accounting == nil || len(result.Tree.Children) != 1 {
		return nil, fmt.Errorf("目录检查结果与请求不一致")
	}
	// The scan resolves the root again after preflight. Reject a changed symlink.
	root := result.Tree.Children[0]
	if root == nil || root.Path != path || root.Kind == "symlink" {
		return nil, fmt.Errorf("检查期间目录路径已改变：%s", path)
	}
	return result, nil
}

func validateDetailPath(path string, c Config, dataDir string) (string, error) {
	if !filepath.IsAbs(path) || len(path) > 4096 || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("细查路径必须是宿主机绝对路径")
	}
	path = fsutil.Canonical(path)
	for _, p := range append(append([]string{}, c.Exclude...), dataDir, "/proc", "/sys", "/dev", "/run") {
		if p != "" && within(path, fsutil.Canonical(p)) {
			return "", fmt.Errorf("该路径已被排除或属于虚拟文件系统")
		}
	}
	if strings.Contains(path, "/merged/") || strings.HasSuffix(path, "/merged") {
		return "", fmt.Errorf("请扫描物理存储路径；不能细查 Docker merged 视图")
	}
	for _, m := range mountTable() {
		if within(path, m.Path) && strings.Contains(" proc sysfs tmpfs devtmpfs overlay squashfs ", " "+m.FS+" ") {
			return "", fmt.Errorf("该路径属于虚拟或合并挂载")
		}
	}
	return path, nil
}
