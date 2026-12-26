package containers

import (
	"database/sql"
	"strings"

	"project-alpha/internal/platform"
)

func inspectionOwner(c inspection) string {
	if owner, ok := c.Config.Labels["project-alpha.owner"]; ok {
		return owner
	}
	return strings.TrimPrefix(c.Name, "/")
}

func candidates(db *sql.DB) (any, error) {
	rows, err := platform.ContainerCandidates(db)
	return map[string]any{"containers": rows}, err
}
