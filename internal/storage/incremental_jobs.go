package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (d *Store) readSnapshot(id string) (*Snapshot, error) {
	var status string
	err := d.SQL.QueryRow("SELECT status FROM jobs WHERE id=?", id).Scan(&status)
	if err == sql.ErrNoRows {
		return nil, httpapi.NewError(404, "扫描任务不存在")
	}
	if err != nil {
		return nil, err
	}
	if status != "completed" {
		return nil, httpapi.NewError(409, "该任务尚未生成完整结果")
	}
	if result, err := d.storedSnapshot(id); err != sql.ErrNoRows {
		return result, err
	}
	raw, err := os.ReadFile(filepath.Join(d.Directory, "results", id, "snapshot.json"))
	if err != nil {
		return nil, httpapi.NewError(503, "该扫描结果文件无法读取")
	}
	var result Snapshot
	if json.Unmarshal(raw, &result) != nil || result.Tree == nil {
		return nil, httpapi.NewError(503, "该扫描结果文件无法读取")
	}
	if err := ValidateSnapshotVersion(result.SchemaVersion); err != nil {
		return nil, httpapi.NewError(503, err.Error())
	}
	if err := validateSnapshotDocker(result.Docker); err != nil {
		return nil, httpapi.NewError(503, err.Error())
	}
	if err := validateSnapshotOrigins(&result); err != nil {
		return nil, err
	}
	if err := validateIncrementalNodes(snapshotNodes(result.Tree)); err != nil {
		return nil, httpapi.NewError(503, err.Error())
	}
	result.JobID = id
	return &result, nil
}

// Admission only needs a revision and one node. Loading every saved node here
// would duplicate the worker's full read while holding the manager lock.
func (d *Store) validateIncrementalRequest(id, path string, revision int64) error {
	if err := validateIncrementalPath(path); err != nil {
		return err
	}
	var current int64
	var version int
	var kind string
	err := d.SQL.QueryRow(`SELECT r.revision,json_extract(r.metadata,'$.schema_version'),
 coalesce(json_extract(n.value,'$.kind'),'') FROM snapshot_records r
 LEFT JOIN snapshot_nodes n ON n.job_id=r.job_id AND n.path=? WHERE r.job_id=?`, path, id).Scan(&current, &version, &kind)
	if err == sql.ErrNoRows {
		// The first exploration reads the immutable baseline file; later
		// explorations use the indexed current record above.
		base, err := d.readSnapshot(id)
		if err != nil {
			return err
		}
		if base.Revision != revision {
			return httpapi.NewError(409, "扫描记录已更新，请刷新结果后重试")
		}
		return validateIncrementalTarget(base, path)
	}
	if err != nil {
		return err
	}
	if err := ValidateSnapshotVersion(version); err != nil {
		return err
	}
	if current != revision {
		return httpapi.NewError(409, "扫描记录已更新，请刷新结果后重试")
	}
	if kind != "directory" {
		return httpapi.NewError(400, "只能继续分析扫描记录中已有的物理目录")
	}
	return nil
}

// StartIncremental validates and queues a refresh in the manager loop.
func (m *Manager) StartIncremental(actor, id, path string, revision int64, depth int) (object, error) {
	if err := validateIncrementalDepth(depth); err != nil {
		return nil, err
	}
	return m.submit(scanRequest{action: "expand", actor: actor, id: id, path: path, revision: revision, depth: depth})
}

func (m *Manager) expandLocked(req *scanRequest) (object, error) {
	id, path, revision := req.id, req.path, req.revision
	job, err := m.db.job(id)
	if err != nil {
		return nil, err
	}
	if job["trigger"] == "incremental" {
		return nil, httpapi.NewError(400, "请在原扫描记录上继续分析")
	}
	if job["status"] != "completed" {
		return nil, httpapi.NewError(409, "该任务尚未生成完整结果")
	}
	if err = m.db.validateIncrementalRequest(id, path, revision); err != nil {
		return nil, err
	}
	var plan scanPlan
	if err = json.Unmarshal([]byte(httpapi.JSONText(job["config"])), &plan); err != nil {
		return nil, err
	}
	if _, err = validateDetailPath(path, plan.Config, m.db.Directory); err != nil {
		return nil, httpapi.NewError(400, err.Error())
	}
	plan.BaseJobID = id
	plan.BaseRevision = revision
	plan.IncrementalPath = path
	plan.Root = []string{path}
	plan.IncludeDockerRoot = false
	plan.MaxDepth = req.depth
	plan.MaxNodes = maxScanNodes
	settings, err := m.db.config()
	if err != nil {
		return nil, err
	}
	plan.ScanMode = settings.Value.ScanMode
	return m.startPlanLocked(req.actor, "incremental", plan)
}

type scanWorker struct {
	db   *Store
	id   string
	plan scanPlan
}

func (p scanWorker) publish(ctx context.Context, previous, result *Snapshot, progress object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d, id, plan := p.db, p.id, p.plan
	var write *snapshotWrite
	if plan.BaseJobID != "" {
		if previous == nil || previous.Revision != plan.BaseRevision || result.Revision != plan.BaseRevision+1 {
			return fmt.Errorf("目录发布基准版本已变化")
		}
		// Revision zero lives in snapshot.json. The first expansion seeds SQL.
		if plan.BaseRevision == 0 {
			previous = nil
		}
		var err error
		write, err = prepareSnapshotWrite(ctx, plan.IncrementalPath, previous, result)
		if err != nil {
			return err
		}
	}
	return d.Transaction(func(tx *sql.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		change := jobChange{status: "completed", id: id, result: result, progress: progress}
		if err := change.apply(ctx, tx); err != nil {
			return err
		}
		if write == nil {
			return nil
		}
		return p.storeDirectory(ctx, tx, write)
	})
}

func (p scanWorker) storeDirectory(ctx context.Context, tx *sql.Tx, write *snapshotWrite) error {
	plan, result := p.plan, write.result
	var revision int64
	var actor string
	err := tx.QueryRow(`SELECT j.created_by, coalesce(r.revision,0) FROM jobs j
 LEFT JOIN snapshot_records r ON r.job_id=? WHERE j.id=?`, plan.BaseJobID, p.id).Scan(&actor, &revision)
	if err != nil {
		return err
	}
	if revision != plan.BaseRevision {
		return fmt.Errorf("扫描记录版本已变化，目录结果未发布")
	}
	if err := write.store(ctx, tx, plan.BaseJobID); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO snapshot_changes(job_id,revision,path) VALUES(?,?,?) ON CONFLICT(job_id,path) DO UPDATE SET revision=excluded.revision", plan.BaseJobID, result.Revision, plan.IncrementalPath); err != nil {
		return err
	}
	r, err := tx.Exec("UPDATE jobs SET allocated=?,files=?,warnings=?,progress=json_set(progress,'$.allocated',?,'$.record_allocated',?) WHERE id=? AND status='completed'", result.Tree.Allocated, result.Tree.Files, len(result.Warnings), result.Tree.Allocated, result.Tree.Allocated, plan.BaseJobID)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("原扫描记录不可更新")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return platform.Audit(tx, actor, "scan.expand", plan.BaseJobID+" / "+plan.IncrementalPath+" / "+p.id)
}
