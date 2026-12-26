package bastion

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
	"project-alpha/internal/tailscale"
)

type accessAction uint8

const (
	publishAccess accessAction = iota + 1
	revokeAccess
	reviewInvite
	ensureNodeKeys
	cleanFreeKey
)

type accessTask struct {
	action                          accessAction
	ctx                             context.Context
	id, node, entry, resolve, actor string
	absent                          bool
	result                          chan error
}

// One consumer per share orders invitation changes and all remote key writes.
type accessQueue struct {
	platform.WorkQueue[accessTask]
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (q *accessQueue) enter() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return httpapi.NewError(503, "总控正在关闭")
	}
	q.wg.Add(1)
	return nil
}

func (q *accessQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.wg.Wait()
}

func (q *accessQueue) submit(h *Handler, job accessTask) error {
	if err := q.enter(); err != nil {
		return err
	}
	defer q.wg.Done()
	if err := job.ctx.Err(); err != nil {
		return err
	}
	if job.action == publishAccess {
		if err := h.DB.Transaction(func(tx *sql.Tx) error { return h.allocate(tx, job.id) }); err != nil {
			return err
		}
	}
	node := job.node
	if job.action != ensureNodeKeys && job.action != cleanFreeKey {
		a, err := h.Access(job.id)
		if err != nil {
			return err
		}
		node = a.TailscaleID
	}
	job.result = make(chan error, 1)
	if q.Submit(node, job) {
		q.wg.Add(1)
		go q.process(h, node)
	}
	return <-job.result
}

func (q *accessQueue) process(h *Handler, node string) {
	defer q.wg.Done()
	for {
		job, ok := q.Next(node)
		if !ok {
			return
		}
		job.result <- job.apply(h, node)
	}
}

func (job accessTask) apply(h *Handler, node string) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	switch job.action {
	case cleanFreeKey:
		return h.keys.cleanEntry(job.ctx, h.RemoteCommand, node, job.entry, job.actor)
	case ensureNodeKeys:
		return h.keys.syncNode(job.ctx, h.RemoteCommand, node, "", false)
	case publishAccess, revokeAccess, reviewInvite:
	default:
		return fmt.Errorf("无效的分享节点操作")
	}
	a, err := h.Access(job.id)
	if err != nil {
		return err
	}
	if node != a.TailscaleID {
		return httpapi.NewError(409, "分享节点已变化，请重试")
	}
	if job.action == reviewInvite {
		return refreshInvite(job.ctx, h.DB, h.Tailscale, a, job.resolve, job.absent, job.actor)
	}
	return h.applyAccess(job.ctx, a, job.action == revokeAccess)
}

func previousInvites(db *sql.DB, id string) (map[string]bool, error) {
	var raw string
	if err := db.QueryRow("SELECT invite_before FROM member_access WHERE member_id=?", id).Scan(&raw); err != nil {
		return nil, err
	}
	var before []tailscale.Invite
	if err := json.Unmarshal([]byte(raw), &before); err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, v := range before {
		known[v.ID] = true
	}
	return known, nil
}

func accessChanged(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return httpapi.NewError(409, "分享状态已变化，请刷新后重试")
	}
	return nil
}

func recordInvite(tx *sql.Tx, id, state string, v tailscale.Invite, detail string) error {
	now := platform.Now()
	switch state {
	case "creating":
		return accessChanged(tx.Exec("UPDATE member_access SET invite_state='creating',invite_before=?,updated_at=? WHERE member_id=? AND invite_state='pending'", detail, now, id))
	case "unknown":
		return accessChanged(tx.Exec("UPDATE member_access SET invite_state='unknown',error=?,updated_at=? WHERE member_id=? AND invite_state='creating'", detail, now, id))
	case "pending":
		return accessChanged(tx.Exec("UPDATE member_access SET invite_state='pending',error='',updated_at=? WHERE member_id=? AND invite_state IN ('unknown','creating')", now, id))
	case "invited":
		return accessChanged(tx.Exec("UPDATE member_access SET invite_id=?,invite_url=?,invite_state='invited',accepted_by='',error='',updated_at=? WHERE member_id=? AND invite_state IN ('creating','unknown','invited')", v.ID, v.URL, now, id))
	case "accepted":
		return accessChanged(tx.Exec("UPDATE member_access SET invite_id=?,invite_url=?,invite_state='accepted',accepted_by=?,error='',updated_at=? WHERE member_id=? AND invite_state IN ('creating','unknown','invited','accepted')", v.ID, v.URL, v.AcceptedBy.LoginName, now, id))
	case "deleted":
		return accessChanged(tx.Exec("UPDATE member_access SET invite_state='deleted',invite_url='',updated_at=? WHERE member_id=? AND invite_state IN ('pending','invited','accepted')", now, id))
	}
	return fmt.Errorf("无效的邀请状态 %q", state)
}

func RecoverInvites(tx *sql.Tx) error {
	rows, err := platform.Rows(tx.Query("SELECT member_id FROM member_access WHERE invite_state='creating'"))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err = recordInvite(tx, row["member_id"].(string), "unknown", tailscale.Invite{}, "服务中断，邀请创建结果需核对"); err != nil {
			return err
		}
	}
	return nil
}

func applyInvite(ctx context.Context, db *platform.Database, network Network, a Access, remove bool) error {
	save := func(state string, v tailscale.Invite, detail string) error {
		return db.Transaction(func(tx *sql.Tx) error { return recordInvite(tx, a.MemberID, state, v, detail) })
	}
	if remove {
		switch a.InviteState {
		case "creating", "unknown":
			return fmt.Errorf("Tailscale 邀请结果待核对，需管理员关联邀请后再删除")
		case "deleted":
			return nil
		}
		if a.InviteID != "" {
			if err := network.DeleteInvite(ctx, a.InviteID); err != nil {
				return err
			}
		}
		return save("deleted", tailscale.Invite{}, "")
	}
	if a.InviteState != "pending" {
		return nil
	}
	if a.TailscaleID == "" {
		return fmt.Errorf("暂无可分配的 Tailscale 节点")
	}
	before, err := network.Invites(ctx, a.TailscaleID)
	if err != nil {
		return err
	}
	if err = save("creating", tailscale.Invite{}, httpapi.JSONText(before)); err != nil {
		return err
	}
	invite, err := network.CreateInvite(ctx, a.TailscaleID)
	if err == nil {
		return save("invited", invite, "")
	}
	state := "unknown"
	if tailscale.CreationRejected(err) {
		state = "pending"
	}
	return errors.Join(err, save(state, tailscale.Invite{}, err.Error()))
}

func RemoveMemberAccess(tx *sql.Tx, id string) error {
	if _, err := tx.Exec("DELETE FROM member_key_revocations WHERE member_id=?", id); err != nil {
		return err
	}
	return accessChanged(tx.Exec("DELETE FROM member_access WHERE member_id=? AND key_state='deleted' AND invite_state='deleted'", id))
}
