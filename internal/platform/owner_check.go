package platform

import (
	"database/sql"

	"project-alpha/internal/httpapi"
)

// CheckContainerOwner includes the latest scanned containers that have not yet
// been imported. Explicit overlays override Docker labels, including empty ones.
func (d *Database) CheckContainerOwner(tx *sql.Tx, id, owner string) error {
	if owner == "" {
		return nil
	}
	var conflict bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM owners WHERE owner=? AND container_id<>?)`, owner, id).Scan(&conflict)
	if err != nil {
		return err
	}
	if !conflict {
		ids, err := d.ScannedOwnerIDs(tx, owner, false)
		if err != nil {
			return err
		}
		delete(ids, id)
		conflict = len(ids) > 0
	}
	if conflict {
		return httpapi.NewError(409, "该使用者在此 node 已有容器；每个用户每个节点最多一个容器")
	}
	return nil
}

func (d *Database) SetContainerOwner(tx *sql.Tx, id, owner string) error {
	if err := d.CheckContainerOwner(tx, id, owner); err != nil {
		return err
	}
	_, err := tx.Exec("INSERT INTO owners(container_id,owner) VALUES(?,?) ON CONFLICT(container_id) DO UPDATE SET owner=excluded.owner", id, owner)
	return err
}

func ContainerOwners(q Queryer) (map[string]string, error) {
	rows, err := Rows(q, ContainerOwnersSQL)
	if err != nil {
		return nil, err
	}
	owners := make(map[string]string, len(rows))
	for _, row := range rows {
		owners[row["container_id"].(string)] = row["owner"].(string)
	}
	return owners, nil
}
