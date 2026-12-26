package mihomo

import (
	"database/sql"
	_ "embed"
)

//go:embed schema.sql
var schema string

func Initialize(tx *sql.Tx) error {
	_, err := tx.Exec(schema)
	return err
}
