package containers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"project-alpha/internal/containerorigin"
	"project-alpha/internal/platform"
)

func rootlessQuery(ctx context.Context, socket string, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := runServiceDocker(cmdCtx, "unix://"+socket, args, "")
	if cmdCtx.Err() != nil {
		return "", cmdCtx.Err()
	}
	return out, err
}

// RootlessContainers verifies the configured engine rather than trusting names,
// labels, or a caller-supplied socket. Stopped containers can also be assigned.
func RootlessContainers(ctx context.Context, db *platform.Database) ([]string, error) {
	socket, err := RootlessControlSocket(db)
	if err != nil {
		return nil, err
	}
	info, err := rootlessQuery(ctx, socket, "info", "--format", "{{json .SecurityOptions}}")
	if err != nil {
		return nil, fmt.Errorf("无法验证 rootless Docker 引擎: %w", err)
	}
	var security []string
	if err := json.Unmarshal([]byte(info), &security); err != nil || !slices.Contains(security, "name=rootless") {
		return nil, fmt.Errorf("配置的 Docker 引擎不是 rootless，拒绝登记归属")
	}
	raw, err := rootlessQuery(ctx, socket, "ps", "-a", "--no-trunc", "--format", "{{.ID}}")
	if err != nil {
		return nil, fmt.Errorf("无法读取 rootless Docker 容器: %w", err)
	}
	ids := strings.Fields(raw)
	for _, id := range ids {
		if !containerorigin.ValidID(id) {
			return nil, fmt.Errorf("rootless Docker 返回无效容器 ID")
		}
	}
	return ids, nil
}

// SetRootlessOwners records an administrator's explicit attribution separately
// from observed creation provenance. Empty owner removes the manual binding;
// historical GPU intervals and the primary container's one-to-one slot stay put.
func SetRootlessOwners(ctx context.Context, db *platform.Database, ids []string, owner, actor string, dryRun bool) error {
	owner = strings.TrimSpace(owner)
	if len(ids) == 0 || len(ids) > 1000 {
		return fmt.Errorf("每次需提供 1–1000 个 rootless 容器完整 ID")
	}
	for _, id := range ids {
		if !containerorigin.ValidID(id) {
			return fmt.Errorf("无效的 rootless 容器完整 ID")
		}
	}
	if owner != "" {
		available, err := RootlessContainers(ctx, db)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !slices.Contains(available, id) {
				return fmt.Errorf("容器不在当前 rootless Docker 引擎中: %s", id)
			}
		}
	}
	return db.SetRootlessOwners(ids, owner, actor, dryRun)
}
