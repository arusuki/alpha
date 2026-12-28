package containers

import (
	"database/sql"

	"project-alpha/internal/platform"
)

func releaseMember(db *platform.Database, id, username, actor string, missing *platform.MissingMemberClaim) error {
	detail := username + " / " + id
	if missing != nil {
		detail += " / 原容器已不存在 " + missing.Container.ID
	}
	return db.Transaction(func(tx *sql.Tx) error {
		if err := platform.RetireMemberSlot(tx, id, username, missing); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "member.containers.unassign", detail)
	})
}
