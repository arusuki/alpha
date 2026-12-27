package cluster

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/nodecatalog"
	"project-alpha/internal/platform"
)

func (h *memberPortal) changeMemberKeys(w http.ResponseWriter, r *http.Request, id string) (int, any, error) {
	var req struct {
		SSHKey string `json:"ssh_public_key"`
	}
	ctx, err := h.provision.beginMemberRequest(w, r, id, &req)
	if err != nil {
		return 0, nil, err
	}
	defer h.provision.wakeProvision()
	defer h.provision.endMember(id)
	if err := h.provision.commands.submit(ctx, &memberCommand{action: changeKeys, id: id, keys: req.SSHKey}); err != nil {
		return 0, nil, err
	}
	return 202, map[string]bool{"ok": true}, nil
}

func (h *memberRunner) updateMemberKeys(id, keys string) error {
	return h.bastion.ChangeMemberKeys(id, keys, func(tx *sql.Tx) error {
		// Include administrator-assigned containers on workers without a provisioning slot.
		ids, err := nodecatalog.WorkerIDs(tx)
		if err != nil {
			return err
		}
		for _, nodeID := range ids {
			if _, err := tx.Exec(`INSERT INTO member_key_sync(member_id,node_id,state) VALUES(?,?,'pending')
 ON CONFLICT(member_id,node_id) DO UPDATE SET state='pending',error='' WHERE state IN ('pending','failed','ready')`, id, nodeID); err != nil {
				return err
			}
		}
		if _, err := queueMemberWork(tx, id); err != nil {
			return err
		}
		return platform.Audit(tx, id, "member.keys.change", id)
	})
}

// Persist definitive worker failures for manual retry. Return only unfinished
// deliveries so the member stays queued when a worker is busy or SQLite fails.
func (h *memberRunner) syncMemberKeys(ctx context.Context, id, username, keys string) error {
	rows, err := platform.Rows(h.DB.SQL.Query("SELECT node_id FROM member_key_sync WHERE member_id=? AND state<>'ready'", id))
	if err != nil {
		return err
	}
	var problems []error
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		nodeID := row["node_id"].(string)
		node, e := h.catalog.Get(nodeID)
		if e == nil {
			callCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
			var out struct {
				OK bool `json:"ok"`
			}
			e = h.call(callCtx, node, "PATCH", httpapi.MemberContainerPrefix+id,
				map[string]string{"username": username, "ssh_public_key": keys},
				platform.User{ID: id, Username: "member:" + username, Role: "admin"}, &out)
			cancel()
			if e == nil && !out.OK {
				e = httpapi.NewError(502, "节点未确认公钥已同步")
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if workerBusy(e) {
			problems = append(problems, e)
			continue
		}
		state, message := "ready", ""
		if e != nil {
			state, message = "failed", e.Error()
		}
		_, persistErr := h.DB.SQL.Exec("UPDATE member_key_sync SET state=?,error=? WHERE member_id=? AND node_id=? AND state IN ('pending','failed')", state, message, id, nodeID)
		if persistErr != nil {
			problems = append(problems, e, persistErr)
		}
	}
	return errors.Join(problems...)
}
