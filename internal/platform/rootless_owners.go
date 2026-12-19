package platform

import (
	"database/sql"
	_ "embed"
	"encoding/json"

	"project-alpha/internal/httpapi"
)

//go:embed rootless_owners.sql
var rootlessOwnersSchema string

// containerOwnersSQL is the live view shared by GPU, online storage and inventory.
// Quota checks still query owners alone, never this expanded view.
const containerOwnersSQL = `SELECT container_id,owner FROM owners
 UNION ALL SELECT r.container_id,o.owner FROM rootless_container_owners r JOIN owners o ON o.container_id=r.owner_container_id`

// Rootless children refer to a primary container, never occupy its owner slot,
// and follow its current ownership (including an explicit unassignment).
func InstallRootlessOwners(tx *sql.Tx) error {
	_, err := tx.Exec(rootlessOwnersSchema)
	return err
}

type RootlessOwnership struct {
	ContainerID      string  `json:"container_id"`
	OwnerContainerID string  `json:"owner_container_id"`
	Owner            string  `json:"owner"`
	UpdatedAt        float64 `json:"updated_at"`
	Actor            string  `json:"actor"`
}

func (db *Database) RootlessOwnerships() ([]RootlessOwnership, error) {
	rows, err := db.SQL.Query(`SELECT r.container_id,r.owner_container_id,o.owner,r.updated_at,r.actor
 FROM rootless_container_owners r JOIN owners o ON o.container_id=r.owner_container_id ORDER BY r.container_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RootlessOwnership{}
	for rows.Next() {
		var row RootlessOwnership
		if err := rows.Scan(&row.ContainerID, &row.OwnerContainerID, &row.Owner, &row.UpdatedAt, &row.Actor); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (db *Database) SetRootlessOwners(ids []string, owner, actor string, dryRun bool) error {
	return db.Transaction(func(tx *sql.Tx) error {
		parent := ""
		if owner != "" {
			err := tx.QueryRow("SELECT container_id FROM owners WHERE owner=?", owner).Scan(&parent)
			if err == sql.ErrNoRows {
				return httpapi.NewError(400, "该使用者在本节点没有已归属的主容器")
			}
			if err != nil {
				return err
			}
			for _, id := range ids {
				var primary bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM owners WHERE container_id=?)", id).Scan(&primary); err != nil {
					return err
				}
				if primary {
					return httpapi.NewError(409, "主容器不能登记为 rootless 子容器: "+id)
				}
			}
		}
		if dryRun {
			return nil
		}
		for _, id := range ids {
			if owner == "" {
				if _, err := tx.Exec("DELETE FROM rootless_container_owners WHERE container_id=?", id); err != nil {
					return err
				}
			} else if _, err := tx.Exec(`INSERT INTO rootless_container_owners(container_id,owner_container_id,updated_at,actor) VALUES(?,?,?,?)
 ON CONFLICT(container_id) DO UPDATE SET owner_container_id=excluded.owner_container_id,updated_at=excluded.updated_at,actor=excluded.actor`, id, parent, Now(), actor); err != nil {
				return err
			}
		}
		detail, err := json.Marshal(map[string]any{"container_ids": ids, "owner": owner, "owner_container_id": parent})
		if err != nil {
			return err
		}
		return Audit(tx, actor, "rootless.owner", string(detail))
	})
}
