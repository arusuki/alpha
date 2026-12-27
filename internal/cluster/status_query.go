package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
)

func (h *memberPortal) requireMetricsAccess(ctx context.Context, node Node, user platform.User) error {
	runner := h.provision.runner
	permissions, err := runner.store.NodePermissions(user.ID)
	if err != nil || permissions.Allows(node.ID) {
		return err
	}
	var inventory Inventory
	if err := runner.call(ctx, node, "GET", httpapi.InventoryPath, nil, user, &inventory); err != nil {
		return err
	}
	username := strings.TrimPrefix(user.Username, "member:")
	for _, c := range inventory.Containers {
		if c.Owner == username {
			return nil
		}
	}
	return httpapi.NewError(403, "无权查看此节点的用量")
}

// Member queries use fixed read-only worker endpoints and per-route query keys.
func (h *memberPortal) memberQuery(r *http.Request, user platform.User, token, endpoint, resource string, keys ...string) (int, any, error) {
	runner := h.provision.runner
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, nil, httpapi.NewError(400, resource+"查询参数无效")
	}
	for key, values := range query {
		if len(values) != 1 || (key != "node_id" && !slices.Contains(keys, key)) {
			return 0, nil, httpapi.NewError(400, resource+"查询参数无效")
		}
	}
	id := query.Get("node_id")
	if !identifier.MatchString(id) {
		return 0, nil, httpapi.NewError(400, "请选择有效的计算节点")
	}
	node, err := runner.catalog.Get(id)
	if err != nil {
		return 0, nil, err
	}
	if node.Kind != "worker" {
		return 0, nil, httpapi.NewError(400, resource+"查询仅支持计算节点")
	}
	timeout := 8 * time.Second
	if endpoint == httpapi.MemberDiskPath && query.Has("after") {
		timeout = 28 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	info, err := runner.nodeInfo(ctx, node)
	if err != nil {
		return 0, nil, httpapi.NewError(502, "节点不可达，暂时无法查询 "+resource)
	}
	if info.ID != node.ID || info.Protocol != Protocol {
		return 0, nil, httpapi.NewError(409, "节点身份或业务协议不匹配，请联系管理员")
	}
	if err := h.requireMetricsAccess(ctx, node, user); err != nil {
		return 0, nil, err
	}
	query.Del("node_id")
	var overview json.RawMessage
	if err := runner.call(ctx, node, "GET", endpoint+"?"+query.Encode(), nil, user, &overview); err != nil {
		return 0, nil, err
	}
	if err := h.requireMetricsAccess(ctx, node, user); err != nil {
		return 0, nil, err
	}
	current, err := members.SessionUser(runner.DB.SQL, token)
	if err != nil {
		return 0, nil, err
	}
	if current.ID != user.ID || current.Username != user.Username {
		return 0, nil, httpapi.NewError(401, "登录已失效，请重新输入密码")
	}
	active, err := runner.catalog.Get(node.ID)
	if err != nil {
		return 0, nil, err
	}
	if active != node {
		return 0, nil, httpapi.NewError(409, "节点配置已变更，请重新连接")
	}
	return 200, overview, nil
}
