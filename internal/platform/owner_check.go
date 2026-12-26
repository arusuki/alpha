package platform

import (
	"context"
	"database/sql"

	"project-alpha/internal/httpapi"
)

func (d *Database) ContainerOwner(id, fallback string) (string, error) {
	var owner string
	err := d.SQL.QueryRow("SELECT owner FROM owners WHERE container_id=?", id).Scan(&owner)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	return owner, err
}

func ClearContainerOwner(tx *sql.Tx, username string) error {
	_, err := tx.Exec("UPDATE owners SET owner='' WHERE owner=? AND owner<>''", username)
	return err
}

func CheckContainerOwner(tx *sql.Tx, id, owner string) error {
	if owner == "" {
		return nil
	}
	var conflict bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM owners WHERE owner=? AND container_id<>?)`, owner, id).Scan(&conflict)
	if err != nil {
		return err
	}
	if conflict {
		return httpapi.NewError(409, "该使用者在此 node 已有容器；每个用户每个节点最多一个容器")
	}
	return nil
}

func SetContainerOwner(tx *sql.Tx, id, owner string) error {
	var child bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM rootless_container_owners WHERE container_id=?)", id).Scan(&child); err != nil {
		return err
	}
	if child {
		return httpapi.NewError(409, "rootless 子容器不能同时登记为主容器")
	}
	if err := CheckContainerOwner(tx, id, owner); err != nil {
		return err
	}
	result, err := tx.Exec("UPDATE owners SET owner=? WHERE container_id=?", owner, id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed > 0 {
		return err
	}
	_, err = tx.Exec("INSERT INTO owners(container_id,owner) VALUES(?,?)", id, owner)
	return err
}

func ContainerOwners(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, containerOwnersSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pairs := make(map[string]string)
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		pairs[key] = value
	}
	return pairs, rows.Err()
}

func (d *Database) OwnedContainer(ctx context.Context, owner string) (string, error) {
	var id string
	err := d.SQL.QueryRowContext(ctx, "SELECT container_id FROM owners WHERE owner=?", owner).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}
