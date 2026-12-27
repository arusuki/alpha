package cluster

import (
	"context"
	"database/sql"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (req *containerApplication) compareChoice(db *sql.DB, id string) (bool, error) {
	var state, mode, target string
	err := db.QueryRow("SELECT state,mode,target_id FROM member_node_resources WHERE member_id=? AND node_id=?", id, req.NodeID).Scan(&state, &mode, &target)
	if err == sql.ErrNoRows && req.PreviousTarget == "" && req.PreviousState == "" {
		return false, nil
	}
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if mode == req.Mode && target == req.ContainerID {
		// A replay after commit retries the current choice without replacing it again.
		req.PreviousTarget, req.PreviousState = "", ""
		return state == "ready", nil
	}
	if mode != "adopt" || target == "" || target != req.PreviousTarget || state != req.PreviousState || (state != "failed" && state != "ready") {
		return false, httpapi.NewError(409, "此节点已有分配计划，请刷新后按原选择重试")
	}
	return false, nil
}

func (p *memberProvision) confirmReplacement(ctx context.Context, node Node, id, username string, req containerApplication) error {
	h := p.runner
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	user := platform.User{ID: id, Username: "member:" + username, Role: "admin"}
	payload := map[string]string{"username": username, "previous_target_id": req.PreviousTarget, "mode": req.Mode, "container_id": req.ContainerID}
	if req.Mode == "adopt" {
		owner, err := h.checkAdoption(ctx, node, username, id, req.ContainerID)
		if err != nil {
			return err
		}
		payload["expected_owner"] = owner
	}
	var confirmed map[string]string
	if err := h.call(ctx, node, "POST", httpapi.MemberContainerPrefix+id+"/reselect", payload, user, &confirmed); err != nil {
		return err
	}
	if confirmed["previous_target_id"] != req.PreviousTarget || confirmed["mode"] != req.Mode || confirmed["container_id"] != req.ContainerID {
		return httpapi.NewError(502, "节点未确认原领养已解除和新选择已预留")
	}
	return nil
}

// A replacement starts a fresh allocation. The delete, reserve and queue
// marker share a transaction so restart sees the old choice or the new one.
func (req containerApplication) clearReplaced(tx *sql.Tx, id, actor string) error {
	if err := nodeTransition(tx.Exec(`DELETE FROM member_node_resources
 WHERE member_id=? AND node_id=? AND mode='adopt' AND target_id=? AND state=?
 AND (container_id='' OR container_id=target_id)`, id, req.NodeID, req.PreviousTarget, req.PreviousState)); err != nil {
		return err
	}
	return platform.Audit(tx, actor, "member.container.reselect", id+" / "+req.NodeID+" / "+req.PreviousTarget)
}
