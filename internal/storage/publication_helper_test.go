package storage

import (
	"context"
	"database/sql"
)

func storeSnapshot(tx *sql.Tx, id, path string, result, previous *Snapshot) error {
	write, err := prepareSnapshotWrite(context.Background(), path, previous, result)
	if err != nil {
		return err
	}
	return write.store(context.Background(), tx, id)
}
