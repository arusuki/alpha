package storage

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

// Store persists storage settings, jobs and snapshots.
type Store struct{ *platform.Database }

func NewStore(db *platform.Database) *Store { return &Store{Database: db} }

//go:embed schema.sql
var schema string

// Initialize creates the storage module's tables and defaults in the platform transaction.
func Initialize(tx *sql.Tx) error {
	if _, err := tx.Exec(schema + platform.DirectoryJobIndex); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO settings(id,value) VALUES(1,?)", httpapi.JSONText(defaultConfig())); err != nil {
		return err
	}
	return platform.InstallRootlessOwners(tx)
}

type Settings struct {
	Value    Config `json:"value"`
	Revision int64  `json:"revision"`
}

func (d *Store) config() (Settings, error) {
	var s Settings
	var raw string
	err := d.SQL.QueryRow("SELECT value,revision FROM settings WHERE id=1").Scan(&raw, &s.Revision)
	if err != nil {
		return s, err
	}
	s.Value, err = parseConfig([]byte(raw))
	return s, err
}

func (d *Store) saveConfig(c Config, revision int64, user platform.User) (Settings, error) {
	if err := c.validate(); err != nil {
		return Settings{}, err
	}
	err := d.Transaction(func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE settings SET value=?,revision=revision+1 WHERE id=1 AND revision=?", httpapi.JSONText(c), revision)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return httpapi.NewError(409, "配置已被其他管理员修改，请重新载入后保存")
		}
		return platform.Audit(tx, user.Username, "settings.update", httpapi.JSONText(c))
	})
	if err != nil {
		return Settings{}, err
	}
	return Settings{c, revision + 1}, nil
}

func (d *Store) job(id string) (object, error) {
	rows, err := platform.Rows(d.SQL, "SELECT jobs.*,coalesce(h.revision,0) AS snapshot_revision FROM jobs LEFT JOIN snapshot_records h ON h.job_id=jobs.id WHERE jobs.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, httpapi.NewError(404, "扫描任务不存在")
	}
	job := rows[0]
	for _, key := range []string{"config", "progress"} {
		var value object
		if err := json.Unmarshal([]byte(job[key].(string)), &value); err != nil {
			return nil, err
		}
		job[key] = value
	}
	return job, nil
}

func (d *Store) jobs(before float64) ([]object, error) {
	return d.jobSummaries(before, 50)
}

func (d *Store) jobSummaries(before float64, limit int) ([]object, error) {
	return platform.Rows(d.SQL, `SELECT j.id,j.status,j.trigger,j.created_at,j.created_by,j.finished_at,j.allocated,j.warnings,coalesce(h.revision,0) AS snapshot_revision
 FROM jobs j LEFT JOIN snapshot_records h ON h.job_id=j.id
 WHERE j.created_at<? AND j.trigger<>'incremental' ORDER BY j.created_at DESC LIMIT ?`, before, limit)
}

func (d *Store) recordRevision(id string) (*int64, error) {
	var revision int64
	err := d.SQL.QueryRow(`SELECT coalesce(h.revision,0) FROM jobs j LEFT JOIN snapshot_records h ON h.job_id=j.id
 WHERE j.id=? AND j.status='completed' AND j.trigger<>'incremental'`, id).Scan(&revision)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &revision, nil
}

func (d *Store) taskSummary(filter string, args ...any) (object, error) {
	rows, err := platform.Rows(d.SQL, `SELECT id,status,trigger,created_at,started_at,finished_at,error,
 CASE WHEN status IN ('queued','running','cancelling') THEN progress ELSE '{}' END AS progress,
 json_extract(config,'$.base_job_id') AS base_job_id,json_extract(config,'$.incremental_path') AS incremental_path
 FROM jobs WHERE `+filter+" LIMIT 1", args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := rows[0]
	var progress object
	if err := json.Unmarshal([]byte(row["progress"].(string)), &progress); err != nil {
		return nil, err
	}
	row["progress"] = progress
	return row, nil
}

type completedScan struct {
	ID         string   `json:"id"`
	Allocated  *int64   `json:"allocated"`
	FinishedAt *float64 `json:"finished_at"`
}

func (d *Store) latest() (*completedScan, error) {
	var scan completedScan
	err := d.SQL.QueryRow(`SELECT id,allocated,finished_at FROM jobs
 WHERE status='completed' AND trigger<>'incremental' ORDER BY finished_at DESC LIMIT 1`).Scan(&scan.ID, &scan.Allocated, &scan.FinishedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &scan, err
}

func (d *Store) owners() (map[string]string, error) {
	return platform.ContainerOwners(d.SQL)
}

func (d *Store) setOwner(cid, owner, actor string) error {
	if !containerPattern.MatchString(cid) || utf8.RuneCountInString(owner) > 100 {
		return httpapi.NewError(400, "容器标识或所属用户无效")
	}
	return d.Transaction(func(tx *sql.Tx) error {
		if err := platform.SetContainerOwner(tx, cid, strings.TrimSpace(owner)); err != nil {
			if platform.IsConstraint(err) {
				return httpapi.NewError(409, "归属修改失败：每用户每节点最多一个容器；已领养容器需先回收。"+err.Error())
			}
			return err
		}
		return platform.Audit(tx, actor, "container.owner", cid+" / "+owner)
	})
}
