package containers

import (
	"database/sql"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (q containerRequest) assignOwner() (int, any, error) {
	value, err := httpapi.RequestBody(q.writer, q.request)
	if err != nil {
		return 0, nil, err
	}
	id := httpapi.FieldString(value, "container_id")
	var owner *string
	if len(value) != 2 || !fullID.MatchString(id) || json.Unmarshal(value["owner"], &owner) != nil || owner == nil || utf8.RuneCountInString(*owner) > 100 {
		return 0, nil, httpapi.NewError(400, "容器标识或所属用户无效")
	}
	op := &operation{containers: []string{id}}
	if !q.handler.ops.try(op) {
		return containerConflict(errBusy)
	}
	defer q.handler.ops.done(op)
	db := q.handler.db
	err = db.Transaction(func(tx *sql.Tx) error {
		if err := db.SetContainerOwner(tx, id, strings.TrimSpace(*owner)); err != nil {
			if platform.IsConstraint(err) {
				return httpapi.NewError(409, "归属修改失败：每用户每节点最多一个容器；已领养容器需先回收。"+err.Error())
			}
			return err
		}
		return platform.Audit(tx, q.user.Username, "container.owner", id+" / "+*owner)
	})
	if err != nil {
		return 0, nil, err
	}
	result := map[string]any{"ok": true}
	if err := q.handler.reconcileRunningService(q.request.Context(), id); err != nil {
		result["warning"] = "容器归属已保存，服务挂载尚未完成，请在节点服务中重试应用：" + err.Error()
	}
	return 200, result, nil
}

// The owner index is unique. Recheck after admission so a reassignment
// between lookup and reservation cannot redirect a credential write.
func (h *Handler) reserveOwner(op *operation, owner string) (Record, error) {
	lookup := func() (Record, error) {
		var r Record
		err := h.db.SQL.QueryRow("SELECT id,name,endpoint,daemon,fingerprint FROM managed_containers WHERE owner=?", owner).Scan(&r.ID, &r.Name, &r.Endpoint, &r.Daemon, &r.Fingerprint)
		if err == sql.ErrNoRows {
			return Record{}, nil
		}
		return r, err
	}
	before, err := lookup()
	if err != nil {
		return Record{}, err
	}
	// With no current target, block new assignments through commit.
	op.node = before.ID == ""
	if !op.node {
		op.containers = []string{before.ID}
	}
	if !h.ops.try(op) {
		return Record{}, errBusy
	}
	current, err := lookup()
	if err == nil && current.ID != before.ID {
		err = errBusy
	}
	if err != nil {
		h.ops.done(op)
	}
	return current, err
}
