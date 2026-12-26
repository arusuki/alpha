package platform

import (
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed containers.sql
var containersSQL string

func InstallContainers(tx *sql.Tx) error {
	_, err := tx.Exec(containersSQL)
	return err
}

//go:embed container_ownership.sql
var containerOwnershipSQL string

func InstallContainerOwnership(tx *sql.Tx) error {
	_, err := tx.Exec(containerOwnershipSQL)
	return err
}

// Older workers wrote both copies in one transaction. Do not choose a winner
// when an imported database disagrees with itself.
func unifyContainerOwners(tx *sql.Tx) error {
	rows, err := Rows(tx.Query("SELECT m.*,o.owner AS assigned_owner FROM managed_containers m LEFT JOIN owners o ON m.id=o.container_id"))
	if err != nil {
		return err
	}
	for _, r := range rows {
		owner, ok := r["owner"].(string)
		if !ok || r["assigned_owner"] != owner {
			return fmt.Errorf("容器 %v 的接管归属与登记归属不一致", r["id"])
		}
	}
	_, err = tx.Exec(`
 DROP TRIGGER managed_owner_insert;
 DROP TRIGGER managed_owner_update;
 DROP TRIGGER overlay_owner_insert;
 DROP TRIGGER overlay_owner_update;
 DROP TRIGGER sync_overlay_insert;
 DROP TRIGGER sync_overlay_update;
 DROP TRIGGER sync_managed_insert;
 DROP TRIGGER sync_managed_update;
 DROP TRIGGER service_mount_owner;
 DROP TRIGGER IF EXISTS link_guard_owner;
 DROP TRIGGER IF EXISTS link_guard_release;
 DROP INDEX managed_container_owner;
 ALTER TABLE managed_containers DROP COLUMN owner;
 ALTER TABLE managed_containers RENAME TO container_records;`)
	if err != nil {
		return err
	}
	return InstallContainerOwnership(tx)
}
