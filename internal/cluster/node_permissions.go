package cluster

import (
	"context"
	"database/sql"
	"net/http"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
)

func (h *memberRunner) requireMemberNode(memberID, nodeID string) error {
	p, err := h.store.NodePermissions(memberID)
	if err != nil {
		return err
	}
	if !p.Allows(nodeID) {
		return httpapi.NewError(403, "没有在此节点拥有容器的权限，请联系管理员")
	}
	return nil
}

func (h *memberPortal) memberNodePermissions(w http.ResponseWriter, r *http.Request, id, actor string) (int, any, error) {
	runner := h.provision.runner
	if r.Method == "GET" {
		p, err := runner.store.NodePermissions(id)
		return 200, p, err
	}
	if r.Method != "PUT" {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	var p members.NodePermissions
	if _, err := h.provision.beginMemberRequest(w, r, id, &p); err != nil {
		return 0, nil, err
	}
	defer h.provision.endMember(id)
	return 200, p, runner.store.SetNodePermissions(id, actor, p)
}

func workerNames(tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.Query("SELECT id,name FROM cluster_nodes WHERE kind='worker'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func (h *memberProvision) validateOwner(ctx context.Context, owner, nodeID string) (string, context.Context, error) {
	id, err := members.ActiveOwnerID(h.runner.DB.SQL, owner)
	if err != nil {
		return "", nil, err
	}
	ctx, err = h.beginMember(ctx, id)
	if err != nil {
		return "", nil, err
	}
	member, err := members.ReadIdentity(h.runner.DB.SQL, id)
	if err == nil && member.Status != "active" {
		err = httpapi.NewError(409, "使用者正在删除")
	}
	if err == nil {
		err = h.runner.requireMemberNode(id, nodeID)
	}
	if err != nil {
		h.endMember(id)
		return "", nil, err
	}
	return id, ctx, nil
}
