package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"project-alpha/internal/httpapi"
)

type ContainerSpec struct {
	Image      string `json:"image"`
	Network    string `json:"network"`
	Port       int    `json:"port"`
	GPUs       string `json:"gpus"`
	LocalProxy bool   `json:"local_proxy"`
	BaseDir    string `json:"base_dir"`
}
type ManagedContainer struct {
	ID          string        `json:"id"`
	Endpoint    string        `json:"endpoint"`
	Daemon      string        `json:"daemon"`
	Name        string        `json:"name"`
	Owner       string        `json:"owner"`
	Spec        ContainerSpec `json:"spec"`
	Fingerprint string        `json:"-"`
	Origin      string        `json:"origin"`
	Gate        string        `json:"-"`
	Initialized bool          `json:"initialized"`
	CreatedAt   float64       `json:"created_at"`
	State       string        `json:"state"`
	Error       string        `json:"error,omitempty"`
}

type LinkIdentity struct {
	Owner, Endpoint, Daemon, Network, Fingerprint string
}

func ReadLinkIdentity(db *sql.DB, id string) (LinkIdentity, error) {
	var identity LinkIdentity
	err := db.QueryRow("SELECT owner,endpoint,daemon,json_extract(spec,'$.network'),fingerprint FROM managed_containers WHERE id=?", id).
		Scan(&identity.Owner, &identity.Endpoint, &identity.Daemon, &identity.Network, &identity.Fingerprint)
	return identity, err
}

func ManagedContainers(db *sql.DB) ([]ManagedContainer, error) {
	rows, err := db.Query("SELECT id,endpoint,daemon,name,owner,spec,fingerprint,origin,gate,initialized,created_at FROM managed_containers ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ManagedContainer{}
	for rows.Next() {
		var r ManagedContainer
		var raw string
		if err = rows.Scan(&r.ID, &r.Endpoint, &r.Daemon, &r.Name, &r.Owner, &raw, &r.Fingerprint, &r.Origin, &r.Gate, &r.Initialized, &r.CreatedAt); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &r.Spec); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func ManagedByOwner(db *sql.DB, owner string) (ManagedContainer, error) {
	var r ManagedContainer
	err := db.QueryRow("SELECT id,name,endpoint,daemon,fingerprint FROM managed_containers WHERE owner=?", owner).Scan(&r.ID, &r.Name, &r.Endpoint, &r.Daemon, &r.Fingerprint)
	if err == sql.ErrNoRows {
		return ManagedContainer{}, nil
	}
	return r, err
}

func ManagedOwner(tx *sql.Tx, r ManagedContainer) (string, error) {
	var owner string
	err := tx.QueryRow("SELECT owner FROM managed_containers WHERE id=? AND endpoint=? AND daemon=?", r.ID, r.Endpoint, r.Daemon).Scan(&owner)
	return owner, err
}

func ImportManaged(tx *sql.Tx, r ManagedContainer) error {
	var owner string
	if err := tx.QueryRow("SELECT COALESCE((SELECT owner FROM owners WHERE container_id=?),'')", r.ID).Scan(&owner); err != nil {
		return err
	}
	if owner != r.Owner {
		return fmt.Errorf("容器原归属已变更，请重新导入")
	}
	return SaveManaged(tx, r, "cli")
}

func SaveManaged(tx *sql.Tx, r ManagedContainer, actor string) error {
	endpoint, err := containerEndpointTx(tx)
	if err != nil {
		return err
	}
	if endpoint != r.Endpoint {
		return fmt.Errorf("Docker endpoint 已变化，请重新核对后登记容器")
	}
	if err := SetContainerOwner(tx, r.ID, r.Owner); err != nil {
		return err
	}
	raw, _ := json.Marshal(r.Spec)
	_, err = tx.Exec("INSERT INTO container_records(id,endpoint,daemon,name,spec,fingerprint,origin,gate,initialized,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)", r.ID, r.Endpoint, r.Daemon, r.Name, string(raw), r.Fingerprint, r.Origin, r.Gate, r.Initialized, Now())
	if err != nil {
		return err
	}
	return Audit(tx, actor, "container."+r.Origin, r.Name+" ("+r.ID+")")
}

func (db *Database) RemoveManaged(r ManagedContainer, actor, action string) error {
	return db.Transaction(func(tx *sql.Tx) error {
		result, err := tx.Exec(`DELETE FROM container_records WHERE id=? AND endpoint=? AND daemon=? AND fingerprint=?
 AND NOT EXISTS(SELECT 1 FROM member_container_slots WHERE container_id=? AND deleted=0)`, r.ID, r.Endpoint, r.Daemon, r.Fingerprint, r.ID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("容器已分配或接管记录已变更，请先核对使用者资源")
		}
		if action == "delete" {
			if err := SetContainerOwner(tx, r.ID, ""); err != nil {
				return err
			}
		}
		return Audit(tx, actor, "container."+action, r.Name+" ("+r.ID+")")
	})
}

func InitializeContainer(tx *sql.Tx, r ManagedContainer, actor string) error {
	result, err := tx.Exec("UPDATE container_records SET initialized=1 WHERE id=? AND fingerprint=?", r.ID, r.Fingerprint)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("容器接管记录已变更")
	}
	return Audit(tx, actor, "container.initialize", r.Name+" ("+r.ID+")")
}

// ContainerInventory reads the shared owner map and managed names at the same revision.
func ContainerInventory(ctx context.Context, db *sql.DB) (map[string]string, map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT o.container_id, o.owner, m.name
 FROM (`+containerOwnersSQL+`) o LEFT JOIN managed_containers m ON m.id=o.container_id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	owners, names := map[string]string{}, map[string]string{}
	for rows.Next() {
		var id, owner string
		var name sql.NullString
		if err := rows.Scan(&id, &owner, &name); err != nil {
			return nil, nil, err
		}
		owners[id] = owner
		if name.Valid {
			names[id] = name.String
		}
	}
	return owners, names, rows.Err()
}

// Only managed containers are offered for adoption, even when Docker is unavailable.
func ContainerCandidates(db *sql.DB) ([]httpapi.ContainerCandidate, error) {
	rows, err := db.Query("SELECT c.id,c.name,c.owner,COALESCE(s.member_id,''),COALESCE(s.username,'') FROM managed_containers c LEFT JOIN member_container_slots s ON s.container_id=c.id AND s.deleted=0 ORDER BY c.name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []httpapi.ContainerCandidate{}
	for rows.Next() {
		var c httpapi.ContainerCandidate
		if err = rows.Scan(&c.ID, &c.Name, &c.Owner, &c.MemberID, &c.ClaimedBy); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
