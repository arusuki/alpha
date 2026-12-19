package containers

import (
	"database/sql"

	"project-alpha/internal/platform"
)

// The ownership triggers synchronize the other table in the same transaction.
func UnassignOwner(tx *sql.Tx, username string) error {
	if err := platform.ClearContainerOwner(tx, username); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE managed_containers SET owner='' WHERE owner=? AND owner<>''", username)
	return err
}
