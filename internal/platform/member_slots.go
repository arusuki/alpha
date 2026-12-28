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

func SaveMemberPlan(tx *sql.Tx, id, owner, previous, raw string) error {
	endpoint, err := creationEndpoint(tx)
	if err != nil {
		return err
	}
	return requireSlotUpdate(tx.Exec(`UPDATE member_container_slots SET plan=?
 WHERE member_id=? AND username=? AND deleted=0 AND mode='create' AND container_id='' AND plan=?
 AND json_extract(?1,'$.endpoint')=?
 AND NOT EXISTS(SELECT 1 FROM container_records WHERE name=?)
 AND NOT EXISTS(SELECT 1 FROM owners WHERE owner=?)`, raw, id, owner, previous, endpoint, "alpha-"+id, owner))
}

func BindMemberContainer(tx *sql.Tx, id string, r ManagedContainer) error {
	return requireSlotUpdate(tx.Exec(`UPDATE member_container_slots SET container_id=?
 WHERE member_id=? AND username=? AND deleted=0 AND mode='create' AND container_id IN ('',?)
 AND json_extract(plan,'$.gate')=? AND json_extract(plan,'$.daemon')=? AND json_extract(plan,'$.endpoint')=?`,
		r.ID, id, r.Owner, r.ID, r.Gate, r.Daemon, r.Endpoint))
}

func requireSlotUpdate(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("分配计划已变更，请重新核对")
	}
	return nil
}

func CheckContainerRemoval(db *sql.DB, id string) error {
	var active bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM member_container_slots WHERE container_id=? AND deleted=0)", id).Scan(&active); err != nil {
		return err
	}
	if active {
		return fmt.Errorf("容器已分配，请先回收使用者资源")
	}
	return nil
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
		if err := requireManagedTarget(tx, requestedMode, container); err != nil {
			return err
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
		if mode == "create" && target == "" {
			_, err = creationEndpoint(tx)
			return err
		}
		return nil
	})
}

type MissingMemberClaim struct {
	Container          ManagedContainer
	ConfiguredEndpoint string
}

func (m *MissingMemberClaim) confirm(tx *sql.Tx, id, username string) error {
	endpoint, err := containerEndpointTx(tx)
	if err != nil {
		return err
	}
	r := m.Container
	var claimed bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM managed_containers c
 JOIN member_container_slots s ON s.container_id=c.id AND s.username=c.owner
 WHERE s.member_id=? AND s.deleted=0 AND c.owner=? AND c.id=? AND c.name=?
 AND c.endpoint=? AND c.daemon=? AND c.fingerprint=?)`,
		id, username, r.ID, r.Name, r.Endpoint, r.Daemon, r.Fingerprint).Scan(&claimed)
	if err != nil {
		return err
	}
	if endpoint != m.ConfiguredEndpoint || !claimed {
		return fmt.Errorf("核对期间容器或分配记录已变化，请刷新后重试")
	}
	return nil
}

func RetireMemberSlot(tx *sql.Tx, id, username string, missing *MissingMemberClaim) error {
	if missing != nil {
		if err := missing.confirm(tx, id, username); err != nil {
			return err
		}
	}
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

type AdoptionChange struct {
	Username      string `json:"username"`
	Previous      string `json:"previous_target_id"`
	Mode          string `json:"mode"`
	Target        string `json:"container_id"`
	ExpectedOwner string `json:"expected_owner"`
}

// Reserve the replacement in the same transaction that proves the former
// claim is gone. Never create a gap in which a delayed PUT can reclaim it.
func ReplaceAdoption(tx *sql.Tx, id, actor string, change AdoptionChange) error {
	var blocked bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM container_records WHERE id=?)
 OR EXISTS(SELECT 1 FROM owners WHERE owner=? OR (container_id=? AND owner<>''))
 OR EXISTS(SELECT 1 FROM member_container_slots WHERE container_id=? AND deleted=0 AND member_id<>?)`,
		change.Previous, change.Username, change.Previous, change.Previous, id).Scan(&blocked)
	if err != nil {
		return err
	}
	if blocked {
		return fmt.Errorf("原容器、预留或使用者归属尚未解除，不能重选")
	}
	if change.Mode == "adopt" {
		var owner string
		if err := tx.QueryRow("SELECT owner FROM managed_containers WHERE id=?", change.Target).Scan(&owner); err != nil {
			return err
		}
		if owner != change.ExpectedOwner {
			return fmt.Errorf("新目标容器归属已变化，请刷新后重试")
		}
	} else if _, err := creationEndpoint(tx); err != nil {
		return err
	}
	err = requireSlotUpdate(tx.Exec(`INSERT INTO member_container_slots(member_id,username,plan,deleted,mode,container_id)
 VALUES(?,?,'',0,?,?) ON CONFLICT(member_id) DO UPDATE SET mode=excluded.mode,container_id=excluded.container_id
 WHERE username=excluded.username AND deleted=0 AND plan=''
 AND ((mode='adopt' AND container_id IN ('',?)) OR (mode=excluded.mode AND container_id=excluded.container_id))`,
		id, change.Username, change.Mode, change.Target, change.Previous))
	if err != nil {
		return err
	}
	return Audit(tx, actor, "member.container.reselect", id+" / "+change.Previous+" -> "+change.Mode+" "+change.Target)
}

func requireManagedTarget(tx *sql.Tx, mode, target string) error {
	if mode != "adopt" {
		return nil
	}
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM managed_containers WHERE id=?)", target).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("容器未接管，请先通过 CLI 导入")
	}
	return nil
}
