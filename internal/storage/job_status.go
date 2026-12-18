package storage

import (
	"context"
	"database/sql"
	"fmt"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (d *Store) queueJob(actor, trigger string, plan scanPlan) (string, error) {
	var id string
	err := d.Transaction(func(tx *sql.Tx) error {
		if plan.BaseJobID != "" {
			err := tx.QueryRow("SELECT id FROM jobs WHERE trigger='incremental' AND json_extract(config,'$.base_job_id')=? ORDER BY created_at DESC LIMIT 1", plan.BaseJobID).Scan(&id)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
		}
		var err error
		var updated sql.Result
		if id == "" {
			id = platform.RandomHex(16)
			updated, err = tx.Exec("INSERT INTO jobs(id,status,trigger,created_by,created_at,config) VALUES(?,'queued',?,?,?,?)", id, trigger, actor, platform.Now(), httpapi.JSONText(plan))
		} else {
			updated, err = tx.Exec("UPDATE jobs SET status='queued',created_by=?,created_at=?,started_at=NULL,finished_at=NULL,error=NULL,progress='{}',allocated=NULL,files=NULL,warnings=NULL,config=? WHERE id=? AND status IN ('completed','failed','cancelled','interrupted')", actor, platform.Now(), httpapi.JSONText(plan), id)
		}
		if platform.IsConstraint(err) {
			return httpapi.NewError(409, "已有扫描正在执行，请等待完成或取消当前任务")
		}
		if err != nil {
			return err
		}
		n, err := updated.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return httpapi.NewError(409, "已有目录扫描正在执行")
		}
		if trigger == "scheduled" {
			if _, err = tx.Exec("UPDATE settings SET schedule_last_run=? WHERE id=1", platform.Now()); err != nil {
				return err
			}
		}
		return platform.Audit(tx, actor, "scan.start", id+" / "+trigger)
	})
	return id, err
}

type jobChange struct {
	id, status, actor, failure string
	result                     *Snapshot
	progress                   object
}

func (d *Store) changeJob(change jobChange) error {
	return d.Transaction(func(tx *sql.Tx) error {
		return change.apply(context.Background(), tx)
	})
}

// Publication uses the same transaction for the completed job and its revision.
// All other transitions also test the previous state in the write itself.
func (c jobChange) apply(ctx context.Context, tx *sql.Tx) error {
	var r sql.Result
	var err error
	now := platform.Now()
	switch c.status {
	case "interrupted":
		_, err = tx.ExecContext(ctx, "UPDATE jobs SET status='interrupted',finished_at=?,error='服务重启，之前的扫描未完成' WHERE status IN ('queued','running','cancelling')", now)
		return err
	case "running":
		r, err = tx.ExecContext(ctx, "UPDATE jobs SET status='running',started_at=? WHERE id=? AND status='queued'", now, c.id)
	case "cancelling":
		r, err = tx.ExecContext(ctx, "UPDATE jobs SET status='cancelling' WHERE id=? AND status IN ('queued','running')", c.id)
	case "cancelled":
		r, err = tx.ExecContext(ctx, "UPDATE jobs SET status='cancelled',finished_at=?,error='任务已取消' WHERE id=? AND status='cancelling'", now, c.id)
	case "failed":
		r, err = tx.ExecContext(ctx, "UPDATE jobs SET status='failed',finished_at=?,error=? WHERE id=? AND status IN ('queued','running')", now, c.failure, c.id)
	case "completed":
		tree := c.result.Tree
		r, err = tx.ExecContext(ctx, "UPDATE jobs SET status='completed',finished_at=?,allocated=?,files=?,warnings=?,progress=? WHERE id=? AND status='running'", now, tree.Allocated, tree.Files, len(c.result.Warnings), httpapi.JSONText(c.progress), c.id)
	default:
		return fmt.Errorf("未知扫描任务状态 %q", c.status)
	}
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if c.status == "cancelling" {
		if n != 1 {
			return httpapi.NewError(409, "任务已结束或正在取消")
		}
		return platform.Audit(tx, c.actor, "scan.cancel", c.id)
	}
	if n != 1 {
		return context.Canceled
	}
	return nil
}
