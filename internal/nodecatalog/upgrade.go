package nodecatalog

import (
	"database/sql"

	"project-alpha/internal/credentials"
)

// All pre-upgrade tokens are plaintext, including tokens starting with "v1:".
func UpgradeTokens(tx *sql.Tx, directory, instanceID string) error {
	rows, err := tx.Query("SELECT id,token FROM cluster_nodes ORDER BY id")
	if err != nil {
		return err
	}
	defer rows.Close()
	var nodes []Node
	for rows.Next() {
		var n Node
		if err := rows.Scan(&n.ID, &n.Token); err != nil {
			return err
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c := Catalog{Directory: directory, InstanceID: instanceID}
	for i, n := range nodes {
		encoded, err := credentials.Encrypt(directory, keyFile, c.purpose(n.ID), n.Token, i > 0)
		if err != nil {
			return err
		}
		if err := changed(tx.Exec("UPDATE cluster_nodes SET token=? WHERE id=?", encoded, n.ID)); err != nil {
			return err
		}
	}
	return nil
}
