package containers

import (
	"database/sql"
	"strings"

	"project-alpha/internal/httpapi"
)

func inspectionOwner(c inspection) string {
	if owner, ok := c.Config.Labels["project-alpha.owner"]; ok {
		return owner
	}
	return strings.TrimPrefix(c.Name, "/")
}

// Only managed containers are offered for adoption, even when Docker is unavailable.
func candidates(db *sql.DB) (any, error) {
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
	return map[string]any{"containers": out}, rows.Err()
}
