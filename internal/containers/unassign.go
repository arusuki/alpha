package containers

import (
	"database/sql"

	"project-alpha/internal/platform"
)

func releaseMember(db *platform.Database, id, username, actor string) error {
	return db.Transaction(func(tx *sql.Tx) error {
		if err := platform.RetireMemberSlot(tx, id, username); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "member.containers.unassign", username+" / "+id)
	})
}
