package containers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (h *containerLifecycle) assignOwner(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return 0, nil, err
	}
	id := httpapi.FieldString(value, "container_id")
	var owner *string
	if len(value) != 2 || !fullID.MatchString(id) || json.Unmarshal(value["owner"], &owner) != nil || owner == nil || utf8.RuneCountInString(*owner) > 100 {
		return 0, nil, httpapi.NewError(400, "容器标识或所属用户无效")
	}
	op := &operation{containers: []string{id}}
	if !h.ops.try(op) {
		return containerConflict(errBusy)
	}
	defer h.ops.done(op)
	err = h.db.Transaction(func(tx *sql.Tx) error {
		if err := platform.SetContainerOwner(tx, id, strings.TrimSpace(*owner)); err != nil {
			if platform.IsConstraint(err) {
				return httpapi.NewError(409, "归属修改失败：每用户每节点最多一个容器；已领养容器需先回收。"+err.Error())
			}
			return err
		}
		return platform.Audit(tx, user.Username, "container.owner", id+" / "+*owner)
	})
	if err != nil {
		return 0, nil, err
	}
	result := map[string]any{"ok": true}
	if err := h.services.reconcileRunningService(r.Context(), id); err != nil {
		result["warning"] = "容器归属已保存，服务挂载尚未完成，请在节点服务中重试应用：" + err.Error()
	}
	return 200, result, nil
}

// The owner index is unique. Recheck after admission so a reassignment
// between lookup and reservation cannot redirect a credential write.
func (h *memberManager) reserveOwner(op *operation, owner string) (Record, error) {
	before, err := platform.ManagedByOwner(h.db.SQL, owner)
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
	current, err := platform.ManagedByOwner(h.db.SQL, owner)
	if err == nil && current.ID != before.ID {
		err = errBusy
	}
	if err != nil {
		h.ops.done(op)
	}
	return current, err
}
