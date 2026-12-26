package members

import (
	"database/sql"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (h *Handler) ResourceTokenOwner(value string) (string, error) {
	if len(value) != 64 {
		return "", httpapi.NewError(401, "请提供本人资源令牌")
	}
	var id string
	err := h.store.SQL.QueryRow("SELECT id FROM members WHERE resource_token_hash=? AND status='active'", hashCode(value)).Scan(&id)
	if err == sql.ErrNoRows {
		return "", httpapi.NewError(401, "资源令牌无效或使用者正在删除")
	}
	return id, err
}

func (h *Handler) RotateResourceToken(id, actor string) (string, error) {
	token := platform.RandomHex(32)
	err := h.store.Transaction(func(tx *sql.Tx) error {
		if _, e := tx.Exec("UPDATE members SET resource_token_hash=? WHERE id=?", hashCode(token), id); e != nil {
			return e
		}
		return platform.Audit(tx, actor, "member.token.rotate", id)
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// Both transitions share the caller's resource transaction.
func BeginDeletion(tx *sql.Tx, id, actor string) error {
	if _, err := tx.Exec("UPDATE members SET status='deleting' WHERE id=? AND status IN ('active','deleting')", id); err != nil {
		return err
	}
	return platform.Audit(tx, actor, "member.delete.request", id)
}

func FinishDeletion(tx *sql.Tx, id, name string) error {
	result, err := tx.Exec("DELETE FROM members WHERE id=? AND status='deleting'", id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return httpapi.NewError(409, "使用者删除状态已变化，请刷新后重试")
	}
	return platform.Audit(tx, "provisioner", "member.delete", name+" / "+id)
}
