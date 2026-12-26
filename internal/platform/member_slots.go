package platform

import (
	"database/sql"
	"fmt"

	"project-alpha/internal/httpapi"
)

func MemberPlan(db *sql.DB, id string) (string, error) {
	var raw string
	err := db.QueryRow("SELECT plan FROM member_container_slots WHERE member_id=?", id).Scan(&raw)
	return raw, err
}

func SaveMemberPlan(db *sql.DB, id, raw string) error {
	_, err := db.Exec("UPDATE member_container_slots SET plan=? WHERE member_id=?", raw, id)
	return err
}

func MemberDeleted(db *sql.DB, id, name string) (bool, error) {
	var owner string
	var deleted bool
	err := db.QueryRow("SELECT username,deleted FROM member_container_slots WHERE member_id=?", id).Scan(&owner, &deleted)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != name {
		return false, httpapi.NewError(409, "使用者身份不匹配")
	}
	return deleted, nil
}

func (db *Database) ReserveMemberSlot(id, username, requestedMode, container string) error {
	return db.Transaction(func(tx *sql.Tx) error {
		// Validate the target and reserve it together; rejected unmanaged targets
		// must not leave a slot that blocks this member's later choice.
		if requestedMode == "adopt" {
			var exists bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM managed_containers WHERE id=?)", container).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("容器未接管，请先通过 CLI 导入")
			}
		}
		_, err := tx.Exec("INSERT INTO member_container_slots(member_id,username,plan,deleted,mode,container_id) VALUES(?,?,'',0,?,?) ON CONFLICT(member_id) DO NOTHING", id, username, requestedMode, container)
		if err != nil {
			return err
		}
		var owner, mode, target string
		var deleted bool
		if err = tx.QueryRow("SELECT username,deleted,mode,container_id FROM member_container_slots WHERE member_id=?", id).Scan(&owner, &deleted, &mode, &target); err != nil {
			return err
		}
		if owner != username {
			return fmt.Errorf("使用者身份不匹配")
		}
		if deleted {
			return fmt.Errorf("该使用者已删除，不能重新分配资源")
		}
		if mode != requestedMode || mode == "adopt" && target != container {
			return fmt.Errorf("已有分配计划，不能更改领养或新建选择")
		}

		return nil
	})
}

func RetireMemberSlot(tx *sql.Tx, id, username string) error {
	changed, err := tx.Exec("INSERT INTO member_container_slots(member_id,username,plan,deleted) VALUES(?,?,'',1) ON CONFLICT(member_id) DO UPDATE SET deleted=1 WHERE username=excluded.username AND deleted=0", id, username)
	if err != nil {
		return err
	}
	count, err := changed.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("使用者资源已变更，请重试")
	}
	return ClearContainerOwner(tx, username)
}
