package platform

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"project-alpha/internal/httpapi"
)

const SnapshotVersion = 6

// ValidateSnapshotVersion also applies to projections that read only metadata.
func ValidateSnapshotVersion(version int) error {
	if version != SnapshotVersion {
		return fmt.Errorf("不支持的扫描结果版本：%d，需要版本 %d；请使用新的数据目录重新扫描", version, SnapshotVersion)
	}
	return nil
}

// ScanMetadata is shared by inventory and ownership. A full scan lives only
// on disk until the first directory update publishes an indexed revision.
type ScanMetadata struct {
	ID   string
	Data []byte
}

func (d *Database) scanMetadata(rows *sql.Rows) (ScanMetadata, error) {
	var id string
	var indexed sql.NullString
	if err := rows.Scan(&id, &indexed); err != nil {
		return ScanMetadata{}, err
	}
	data := []byte(indexed.String)
	if !indexed.Valid {
		if len(id) != 32 || filepath.Base(id) != id {
			return ScanMetadata{}, httpapi.NewError(503, "扫描记录标识无效")
		}
		raw, err := os.ReadFile(filepath.Join(d.Directory, "results", id, "snapshot.json"))
		if err != nil {
			return ScanMetadata{}, httpapi.NewError(503, "该扫描结果文件无法读取")
		}
		data = raw
	}
	var header struct {
		Version int       `json:"schema_version"`
		Tree    *struct{} `json:"tree"`
	}
	if json.Unmarshal(data, &header) != nil || !indexed.Valid && header.Tree == nil {
		return ScanMetadata{}, httpapi.NewError(503, "该扫描结果文件无法读取")
	}
	if err := ValidateSnapshotVersion(header.Version); err != nil {
		return ScanMetadata{}, httpapi.NewError(503, err.Error())
	}
	return ScanMetadata{id, data}, nil
}

func scanMetadataRows(tx *sql.Tx, limit int) (*sql.Rows, error) {
	return tx.Query(`SELECT j.id,r.metadata FROM jobs j LEFT JOIN snapshot_records r ON r.job_id=j.id
 WHERE j.status='completed' AND j.trigger<>'incremental'
 ORDER BY j.finished_at DESC,j.created_at DESC,j.id DESC LIMIT ?`, limit)
}

func (d *Database) LatestScan(tx *sql.Tx) (ScanMetadata, error) {
	rows, err := scanMetadataRows(tx, 1)
	if err != nil {
		return ScanMetadata{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return ScanMetadata{}, rows.Err()
	}
	return d.scanMetadata(rows)
}

// ScannedOwnerIDs excludes rootless children and explicit overrides, including
// empty ones. Quotas consider the latest scan, revocation covers all history.
func (d *Database) ScannedOwnerIDs(tx *sql.Tx, owner string, history bool) (map[string]bool, error) {
	overrides, err := ContainerOwners(tx)
	if err != nil {
		return nil, err
	}
	limit := 1
	if history {
		limit = -1
	}
	rows, err := scanMetadataRows(tx, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		scan, err := d.scanMetadata(rows)
		if err != nil {
			return nil, err
		}
		var snapshot struct {
			Containers []struct {
				ID, Owner string
				Rootless  bool
			}
		}
		if err = json.Unmarshal(scan.Data, &snapshot); err != nil {
			return nil, err
		}
		for _, c := range snapshot.Containers {
			if _, ok := overrides[c.ID]; !ok && !c.Rootless && c.Owner == owner {
				ids[c.ID] = true
			}
		}
	}
	return ids, rows.Err()
}
