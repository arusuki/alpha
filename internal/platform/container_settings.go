package platform

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

func InitializeContainerSettings(tx *sql.Tx, value string) error {
	_, err := tx.Exec("INSERT INTO container_settings VALUES(1,?)", value)
	return err
}

const readSettings = "SELECT value FROM container_settings WHERE id=1"

func ContainerSettings(db *sql.DB, target any) error {
	return decodeContainerSettings(db.QueryRow(readSettings), target)
}

// Import compares the original settings in the transaction that writes the record.
func ContainerSettingsTx(tx *sql.Tx, target any) error {
	return decodeContainerSettings(tx.QueryRow(readSettings), target)
}

func decodeContainerSettings(row *sql.Row, target any) error {
	var raw string
	if err := row.Scan(&raw); err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), target)
}

func SetContainerSettings(tx *sql.Tx, value string) error {
	result, err := tx.Exec("UPDATE container_settings SET value=? WHERE id=1", value)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("缺少容器配置，无法保存")
	}
	return nil
}

func ContainerEndpoint(db *sql.DB) (string, error) {
	var cfg struct {
		Endpoint string `json:"endpoint"`
	}
	if err := ContainerSettings(db, &cfg); err != nil {
		return "", err
	}
	path, local := strings.CutPrefix(cfg.Endpoint, "unix://")
	if !local || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\n\r?#%") {
		return "", errors.New("需要规范的本机 unix:// Docker endpoint")
	}
	return cfg.Endpoint, nil
}
