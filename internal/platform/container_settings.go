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

type endpointSettings struct {
	Endpoint string `json:"endpoint"`
}

func ContainerSettings(db *sql.DB, target any) error {
	return decodeContainerSettings(db.QueryRow(readSettings), target)
}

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

// Compare against the requested socket so a mismatched setting can be repaired.
func CheckContainerEndpoint(tx *sql.Tx, endpoint string) error {
	var managed, pending bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM container_records WHERE endpoint<>?1),
 EXISTS(SELECT 1 FROM member_container_slots WHERE deleted=0 AND mode='create' AND container_id='' AND plan<>''
 AND json_extract(plan,'$.endpoint') IS NOT ?1)`, endpoint).Scan(&managed, &pending)
	if err != nil {
		return err
	}
	if managed {
		return errors.New("已有容器管理记录绑定其他 Docker endpoint，请先解除对应接管")
	}
	if pending {
		return errors.New("未完成的成员创建计划绑定其他 Docker endpoint，请先按原计划重试或回收资源")
	}
	return nil
}

func creationEndpoint(tx *sql.Tx) (string, error) {
	endpoint, err := containerEndpointTx(tx)
	if err != nil {
		return "", err
	}
	return endpoint, CheckContainerEndpoint(tx, endpoint)
}

func SetContainerSettings(tx *sql.Tx, value string) error {
	var next endpointSettings
	if err := json.Unmarshal([]byte(value), &next); err != nil {
		return err
	}
	if err := ValidateContainerEndpoint(next.Endpoint); err != nil {
		return err
	}
	if err := CheckContainerEndpoint(tx, next.Endpoint); err != nil {
		return err
	}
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

func ValidateContainerEndpoint(endpoint string) error {
	path, local := strings.CutPrefix(endpoint, "unix://")
	if !local || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\n\r?#%") {
		return errors.New("需要规范的本机 unix:// Docker endpoint")
	}
	return nil
}

func ContainerEndpoint(db *sql.DB) (string, error) {
	return readContainerEndpoint(db.QueryRow(readSettings))
}

func containerEndpointTx(tx *sql.Tx) (string, error) {
	return readContainerEndpoint(tx.QueryRow(readSettings))
}

func readContainerEndpoint(row *sql.Row) (string, error) {
	var cfg endpointSettings
	if err := decodeContainerSettings(row, &cfg); err != nil {
		return "", err
	}
	if err := ValidateContainerEndpoint(cfg.Endpoint); err != nil {
		return "", err
	}
	return cfg.Endpoint, nil
}
