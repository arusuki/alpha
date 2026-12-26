package storage

import (
	"database/sql"
	_ "embed"
	"regexp"

	"project-alpha/internal/platform"
)

//go:embed schema.sql
var schema string

// Initialize creates the worker's ownership tables.
func Initialize(tx *sql.Tx) error {
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	return platform.InstallRootlessOwners(tx)
}

type object = map[string]any

var containerPattern = regexp.MustCompile("^[a-f0-9]{64}$")
