package platform

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func InitializeIdentity(tx *sql.Tx, mode string) error {
	_, err := tx.Exec("INSERT INTO service_identity VALUES(1,?,?)", mode, RandomHex(16))
	return err
}

func serviceIdentity(db *sql.DB) (string, string, error) {
	var mode, id string
	err := db.QueryRow("SELECT mode,instance_id FROM service_identity WHERE id=1").Scan(&mode, &id)
	return mode, id, err
}

// CheckMode verifies the identity written by the initialization transaction.
func (d *Database) CheckMode(mode string) (string, error) {
	current, id, err := serviceIdentity(d.SQL)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("data directory has no service identity; use a new data directory")
	}
	if err != nil {
		return "", err
	}
	if current != mode {
		return "", fmt.Errorf("data directory belongs to %s, cannot start %s; use a new data directory", current, mode)
	}
	return id, nil
}

// LockService prevents two services from recovering or scheduling the same work.
func (d *Database) LockService() (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(d.Directory, "service.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("此数据目录已有管理服务正在运行: %w", err)
	}
	return lock, nil
}
