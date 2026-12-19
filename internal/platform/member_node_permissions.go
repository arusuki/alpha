package platform

import (
	"database/sql"
	_ "embed"
)

//go:embed member_node_permissions.sql
var memberNodePermissionsSchema string

func InstallMemberNodePermissions(tx *sql.Tx) error {
	_, err := tx.Exec(memberNodePermissionsSchema)
	return err
}
