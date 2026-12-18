package containers

import (
	"database/sql"

	"project-alpha/internal/platform"
)

// UnassignOwner clears ownership in the shared and managed records together.
func UnassignOwner(db *platform.Database, tx *sql.Tx, username string) error {
	if _, err := tx.Exec(`UPDATE managed_containers SET owner=(SELECT owner FROM owners WHERE container_id=managed_containers.id)
 WHERE owner=? AND EXISTS(SELECT 1 FROM owners WHERE container_id=managed_containers.id AND owner<>?)`, username, username); err != nil {
		return err
	}
	// Empty overrides must survive future scans of immutable Docker labels,
	// including containers present only in historical snapshots.
	ids, err := db.ScannedOwnerIDs(tx, username, true)
	if err != nil {
		return err
	}
	rows, err := platform.Rows(tx, `SELECT container_id FROM owners WHERE owner=?
 UNION SELECT id FROM managed_containers WHERE owner=?`, username, username)
	if err != nil {
		return err
	}
	for _, row := range rows {
		ids[row["container_id"].(string)] = true
	}
	for id := range ids {
		if err = db.SetContainerOwner(tx, id, ""); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE managed_containers SET owner='' WHERE id=?", id); err != nil {
			return err
		}
	}
	return nil
}
