package members

import (
	"database/sql"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type Identity struct {
	Username string
	SSHKey   string
	Status   string
}

func Lookup(tx *sql.Tx, id string) (Identity, error) {
	var m Identity
	err := tx.QueryRow("SELECT username,ssh_public_key,status FROM members WHERE id=?", id).Scan(&m.Username, &m.SSHKey, &m.Status)
	if err == sql.ErrNoRows {
		return m, httpapi.NewError(404, "使用者不存在")
	}
	return m, err
}

func ReadIdentity(db *sql.DB, id string) (Identity, error) {
	tx, err := db.Begin()
	if err != nil {
		return Identity{}, err
	}
	defer tx.Rollback()
	return Lookup(tx, id)
}

func ActiveOwnerID(db *sql.DB, owner string) (string, error) {
	var id string
	err := db.QueryRow("SELECT id FROM members WHERE username=? AND status='active'", owner).Scan(&id)
	if err == sql.ErrNoRows {
		return "", httpapi.NewError(400, "所属用户必须是总控已登记的使用者标识")
	}
	return id, err
}

func Deleting(tx *sql.Tx, owner string) (bool, error) {
	var deleting bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE username=? AND status='deleting')", owner).Scan(&deleting)
	return deleting, err
}

// IDsByUsername excludes profiles, registration data and keys.
func IDsByUsername(db *sql.DB) (map[string]string, error) {
	rows, err := platform.Rows(db.Query("SELECT id,username FROM members"))
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row["username"].(string)] = row["id"].(string)
	}
	return out, nil
}
