package cluster

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"project-alpha/internal/bastion"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
)

func initializeProvision(tx *sql.Tx) error {
	if err := bastion.Initialize(tx); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE TABLE member_node_resources (
 member_id TEXT NOT NULL REFERENCES members(id), node_id TEXT NOT NULL REFERENCES cluster_nodes(id),
 state TEXT NOT NULL, container_id TEXT NOT NULL DEFAULT '',name TEXT NOT NULL DEFAULT '',port INTEGER NOT NULL DEFAULT 0,
 error TEXT NOT NULL DEFAULT '', updated_at REAL NOT NULL,
 mode TEXT NOT NULL DEFAULT 'create' CHECK(mode IN ('create','adopt')), target_id TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(member_id,node_id));
 CREATE TABLE member_work (member_id TEXT PRIMARY KEY REFERENCES members(id),pending INTEGER NOT NULL);
 CREATE TABLE member_key_sync (
 member_id TEXT NOT NULL REFERENCES members(id), node_id TEXT NOT NULL REFERENCES cluster_nodes(id),
 state TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', PRIMARY KEY(member_id,node_id));
 `)
	return err
}

func (h *memberRunner) reserveRegistration(tx *sql.Tx, m members.Member) error {
	if err := h.bastion.Reserve(tx, m); err != nil {
		return err
	}
	nodes, err := workerNames(tx)
	if err != nil {
		return err
	}
	allowed := map[string]bool{}
	count := 0
	for id := range nodes {
		allowed[id] = m.NodePermissions.Allows(id)
		if allowed[id] {
			count++
		}
	}
	if count != len(m.Containers) {
		return httpapi.NewError(409, "请为每个授权节点选择领养、新建或暂不创建；节点列表有变化时请重新载入")
	}
	for _, choice := range m.Containers {
		permitted, exists := allowed[choice.NodeID]
		if !exists {
			return httpapi.NewError(400, "所选节点不存在或不是 worker")
		}
		if !permitted {
			return httpapi.NewError(403, "没有在此节点拥有容器的权限")
		}
		if choice.Mode == "skip" {
			continue
		}
		if err := reserveNode(tx, m.ID, choice); err != nil {
			return err
		}
	}
	_, err = queueMemberWork(tx, m.ID)
	return err
}

// Restore missing work markers without changing the original allocation
// choice or retrying a failure that already has a definite outcome.
func resumeProvision(tx *sql.Tx) error {
	if err := bastion.RecoverInvites(tx); err != nil {
		return err
	}
	rows, err := platform.Rows(tx.Query(`SELECT member_id, MAX(node_work) AS node_work FROM (
 SELECT member_id, 1 AS node_work FROM member_node_resources WHERE state IN ('pending','running','deleting')
 UNION ALL SELECT member_id, 0 FROM member_key_sync WHERE state='pending'
 ) GROUP BY member_id`))
	if err != nil {
		return err
	}
	for _, row := range rows {
		id := row["member_id"].(string)
		if row["node_work"] == int64(0) {
			member, err := members.Lookup(tx, id)
			if err != nil {
				return err
			}
			if member.Status != "active" {
				continue
			}
		}
		if _, err := queueMemberWork(tx, id); err != nil {
			return err
		}
	}
	return nil
}

func reserveNode(tx *sql.Tx, id string, choice members.ContainerChoice) error {
	if choice.NodeID == "" {
		_, err := tx.Exec("UPDATE member_node_resources SET state='pending',error='',updated_at=? WHERE member_id=? AND state='failed'", platform.Now(), id)
		return err
	}

	_, err := tx.Exec("INSERT INTO member_node_resources(member_id,node_id,state,updated_at,mode,target_id) VALUES(?,?,'pending',?,?,?) ON CONFLICT(member_id,node_id) DO UPDATE SET state='pending',error='',updated_at=excluded.updated_at WHERE state='failed' AND mode=excluded.mode AND target_id=excluded.target_id", id, choice.NodeID, platform.Now(), choice.Mode, choice.ContainerID)
	return err
}

// Report whether this operation created the pending work marker.
func queueMemberWork(tx *sql.Tx, id string) (bool, error) {
	result, err := tx.Exec(`INSERT INTO member_work(member_id,pending) VALUES(?,1)
 ON CONFLICT(member_id) DO UPDATE SET pending=1 WHERE pending=0`, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// A failed database write must not strand a pending node or key delivery.
func finishMemberWork(db *platform.Database, id string, removing bool) error {
	_, err := db.SQL.Exec(`UPDATE member_work SET pending=0 WHERE member_id=? AND pending=1
 AND NOT EXISTS (SELECT 1 FROM member_node_resources WHERE member_id=? AND state IN ('pending','running','deleting'))
 AND (? OR NOT EXISTS (SELECT 1 FROM member_key_sync WHERE member_id=? AND state='pending'))`, id, id, removing, id)
	return err
}

func (h *memberRunner) pendingMember(id string) (*members.Identity, error) {
	tx, err := h.DB.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var pending bool
	if err = tx.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending); err == sql.ErrNoRows || err == nil && !pending {
		// A queue snapshot may outlive a synchronous administrator deletion.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := members.Lookup(tx, id)
	return &m, err
}

func (h *memberRunner) provisionMember(ctx context.Context, id string) error {
	m, err := h.pendingMember(id)
	if err != nil || m == nil {
		return err
	}
	name, key, removing := m.Username, m.SSHKey, m.Status == "deleting"
	accessErr := h.bastion.Apply(ctx, id, removing)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	rows, err := platform.Rows(h.DB.SQL.Query("SELECT node_id,state FROM member_node_resources WHERE member_id=?", id))
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	problems := make([]error, len(rows)+1)
	problems[0] = accessErr
	sem := make(chan struct{}, 8)
	for i, row := range rows {
		state := row["state"].(string)
		if removing && state == "failed" {
			problems[i+1] = errors.New("仍有节点回收失败，请重试删除")
			continue
		}
		if !removing && state != "pending" && state != "running" || removing && state == "deleted" {
			continue
		}
		nodeID := row["node_id"].(string)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Go(func() {
			defer func() { <-sem }()
			problems[i+1] = h.applyMemberNode(ctx, id, nodeID, name, key, removing)
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err = errors.Join(problems...)
	if removing && err == nil {
		// The same transaction removes the member and its pending work.
		return deleteMemberRecords(h.DB, id, name)
	}
	if !removing {
		if syncErr := h.syncMemberKeys(ctx, id, name, key); syncErr != nil {
			return errors.Join(err, syncErr)
		}
	}
	return errors.Join(err, finishMemberWork(h.DB, id, removing))
}

func deleteMemberRecords(db *platform.Database, id, name string) error {
	return db.Transaction(func(tx *sql.Tx) error {
		var count int
		if e := tx.QueryRow("SELECT count(*) FROM member_node_resources WHERE member_id=? AND state<>'deleted'", id).Scan(&count); e != nil {
			return e
		}
		if count != 0 {
			return httpapi.NewError(409, "仍有节点未完成容器归属清除，请重试删除")
		}
		if err := bastion.RemoveMemberAccess(tx, id); err != nil {
			return err
		}
		for _, table := range []string{"member_key_sync", "member_node_resources", "member_work"} {
			if _, e := tx.Exec("DELETE FROM "+table+" WHERE member_id=?", id); e != nil {
				return e
			}
		}
		return members.FinishDeletion(tx, id, name)
	})
}

// applyMemberNode runs under exclusive member ownership and persists the result before returning.
func (h *memberRunner) applyMemberNode(ctx context.Context, id, nodeID, name, key string, removing bool) error {
	if !removing {
		if err := h.requireMemberNode(id, nodeID); err != nil {
			persistErr := nodeTransition(h.DB.SQL.Exec("UPDATE member_node_resources SET state='failed',error=?,updated_at=? WHERE member_id=? AND node_id=? AND state IN ('pending','running')", err.Error(), platform.Now(), id, nodeID))
			return errors.Join(err, persistErr)
		}
	}
	var result sql.Result
	var err error
	if removing {
		result, err = h.DB.SQL.Exec(`UPDATE member_node_resources SET state='deleting',error='',updated_at=?
 WHERE member_id=? AND node_id=? AND state IN ('pending','running','ready','failed','deleting')`, platform.Now(), id, nodeID)
	} else {
		result, err = h.DB.SQL.Exec(`UPDATE member_node_resources SET state='running',error='',updated_at=?
 WHERE member_id=? AND node_id=? AND state IN ('pending','running')`, platform.Now(), id, nodeID)
	}
	if err := nodeTransition(result, err); err != nil {
		return err
	}
	out, callErr := h.requestMemberNode(ctx, id, nodeID, name, key, removing)
	if workerBusy(callErr) {
		return callErr
	}
	if callErr != nil && ctx.Err() != nil {
		// No definitive response. Replay the same running/deleting slot.
		return ctx.Err()
	}
	switch {
	case callErr != nil:
		result, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='failed',error=?,updated_at=? WHERE member_id=? AND node_id=? AND state IN ('running','deleting')", callErr.Error(), platform.Now(), id, nodeID)
	case removing:
		result, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='deleted',updated_at=? WHERE member_id=? AND node_id=? AND state='deleting'", platform.Now(), id, nodeID)
	default:
		result, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='ready',container_id=?,name=?,port=?,updated_at=? WHERE member_id=? AND node_id=? AND state='running'", out.ID, out.Name, out.Port, platform.Now(), id, nodeID)
	}
	return errors.Join(callErr, nodeTransition(result, err))
}

// Locked means the worker refused admission before any side effect.
func workerBusy(err error) bool {
	var api *httpapi.Error
	return errors.As(err, &api) && api.Status == http.StatusLocked
}

func nodeTransition(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return httpapi.NewError(409, "节点资源状态已变化，请刷新后重试")
	}
	return err
}

type memberNodeResult struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Port int    `json:"port"`
	OK   bool   `json:"ok"`
}

func (h *memberRunner) requestMemberNode(ctx context.Context, id, nodeID, name, key string, removing bool) (memberNodeResult, error) {
	method := "PUT"
	if removing {
		method = "DELETE"
	}
	var out memberNodeResult
	node, e := h.catalog.Get(nodeID)
	payload := map[string]string{"username": name, "ssh_public_key": key}
	if e == nil && !removing {
		var mode, target string
		e = h.DB.SQL.QueryRow("SELECT mode,target_id FROM member_node_resources WHERE member_id=? AND node_id=?", id, nodeID).Scan(&mode, &target)
		payload["mode"], payload["container_id"] = mode, target
		if e == nil && mode == "adopt" {
			payload["expected_owner"], e = h.checkAdoption(ctx, node, name, id, target)
		}
	}
	if e == nil && !removing {
		payload["password"], e = h.store.InitialPassword(id)
	}
	if e == nil {
		callCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
		defer cancel()
		e = h.call(callCtx, node, method, httpapi.MemberContainerPrefix+id, payload, platform.User{ID: id, Username: "member:" + name, Role: "admin"}, &out)
	}
	if e == nil && !removing && (len(out.ID) != 64 || out.Name == "" || out.Port < 1 || out.Port > 65535) {
		e = httpapi.NewError(502, "节点返回的容器分配无效，请重试核对")
	}
	if e == nil && removing && !out.OK {
		e = httpapi.NewError(502, "节点未确认容器归属已清除")
	}
	return out, e
}

func (h *memberPortal) dispatchMemberResource(w http.ResponseWriter, r *http.Request, id, action string, admin bool, actor string) (int, any, error) {
	if action == "resources" && r.Method == "GET" {
		v, e := h.memberResources(id)
		return 200, v, e
	}
	remove := admin && r.Method == "DELETE" && action == ""
	if r.Method != "POST" && !remove {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	var req containerApplication
	var body any = &struct{}{}
	if action == "containers" {
		body = &req
	}
	ctx, err := h.provision.beginMemberRequest(w, r, id, body)
	if err != nil {
		return 0, nil, err
	}
	code := http.StatusOK
	if action == "retry" {
		code = http.StatusAccepted
		defer h.provision.wakeProvision()
	}
	defer h.provision.endMember(id)
	member, err := members.ReadIdentity(h.provision.runner.DB.SQL, id)
	if err != nil {
		return 0, nil, err
	}
	if remove {
		if err := h.provision.removeMember(ctx, id, actor); err != nil {
			return 0, nil, err
		}
		return 200, map[string]bool{"ok": true}, nil
	}
	if member.Status != "active" {
		return 0, nil, httpapi.NewError(409, "使用者正在删除，不能分配新资源")
	}
	switch {
	case action == "retry":
		err = h.provision.retryMemberResources(ctx, id, actor)
	case admin && action == "token":
		token, err := h.Members.RotateResourceToken(id, actor)
		if err != nil {
			return 0, nil, err
		}
		return 200, map[string]string{"resource_token": token}, nil
	case action == "containers":
		err = h.provision.assignContainer(ctx, id, actor, req)
	default:
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	if err != nil {
		return 0, nil, err
	}
	v, err := h.memberResources(id)
	return code, v, err
}

func (h *memberRunner) retryMember(id, actor string) error {
	return h.DB.Transaction(func(tx *sql.Tx) error {
		if err := reserveNode(tx, id, members.ContainerChoice{}); err != nil {
			return err
		}
		if _, err := queueMemberWork(tx, id); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "member.resources.retry", id)
	})
}

func (h *memberRunner) reserveDeleteMember(id, actor string) error {
	return h.DB.Transaction(func(tx *sql.Tx) error {
		member, err := members.Lookup(tx, id)
		if err != nil {
			return err
		}
		var linked bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM link_endpoints WHERE owner=?)", member.Username).Scan(&linked); err != nil {
			return err
		}
		if linked {
			return httpapi.NewError(409, "请先退出使用者的互联端点")
		}
		if err := members.BeginDeletion(tx, id, actor); err != nil {
			return err
		}
		if err := reserveNode(tx, id, members.ContainerChoice{}); err != nil {
			return err
		}
		// Include every worker: manually created/imported containers may have
		// this owner without a member provisioning slot on that worker.
		nodes, err := workerNames(tx)
		if err != nil {
			return err
		}
		for nodeID := range nodes {
			if err = reserveNode(tx, id, members.ContainerChoice{NodeID: nodeID, Mode: "create"}); err != nil {
				return err
			}
		}

		_, err = queueMemberWork(tx, id)
		return err
	})
}

func (p *memberProvision) removeMember(ctx context.Context, id, actor string) error {
	if err := p.commands.submit(ctx, &memberCommand{action: beginDelete, id: id, actor: actor}); err != nil {
		return err
	}
	if err := p.executor.submit(p.runner, memberExecTask{ctx: ctx, id: id}); err != nil {
		return httpapi.NewError(409, "删除使用者未完成，请处理后重试: "+err.Error())
	}
	return nil
}

type containerApplication struct {
	members.ContainerChoice
	PreviousTarget string `json:"previous_target_id,omitempty"`
	PreviousState  string `json:"previous_state,omitempty"`
}

func (p *memberProvision) checkContainerChoice(ctx context.Context, id string, req *containerApplication) (bool, error) {
	h := p.runner
	if err := h.requireMemberNode(id, req.NodeID); err != nil {
		return false, err
	}
	if err := req.Validate(); err != nil {
		return false, err
	}
	n, e := h.catalog.Get(req.NodeID)
	if e != nil {
		return false, e
	}
	if n.Kind != "worker" {
		return false, httpapi.NewError(400, "只能在 worker 节点创建容器")
	}
	ready, err := req.compareChoice(h.DB.SQL, id)
	if err != nil || ready {
		return ready, err
	}
	info, err := h.probe(ctx, n)
	if err == nil && (info.ID != n.ID || info.Protocol != Protocol) {
		return false, httpapi.NewError(409, "节点身份或协议已变化，请重新连接")
	}
	if err == nil && req.PreviousTarget != "" {
		member, e := members.ReadIdentity(h.DB.SQL, id)
		if e != nil {
			return false, e
		}
		if member.Status != "active" {
			return false, httpapi.NewError(409, "使用者正在删除，不能更改分配")
		}
		err = p.confirmReplacement(ctx, n, id, member.Username, *req)
	}
	return false, err
}

func (p *memberProvision) assignContainer(ctx context.Context, id, actor string, req containerApplication) error {
	ready, err := p.checkContainerChoice(ctx, id, &req)
	if err != nil || ready {
		return err
	}
	cmd := &memberCommand{action: reserveContainer, id: id, actor: actor, choice: req}
	if err = p.commands.submit(ctx, cmd); err != nil {
		return err
	}
	return p.executor.submit(p.runner, memberExecTask{ctx: ctx, id: id, assignment: &cmd.assignment})
}

func (h *memberRunner) reserveAssignment(id, actor string, req containerApplication) (memberAssignment, error) {
	var assignment memberAssignment
	err := h.DB.Transaction(func(tx *sql.Tx) error {
		m, err := members.Lookup(tx, id)
		if err != nil {
			return err
		}
		if m.Status != "active" {
			return httpapi.NewError(409, "使用者正在删除，不能分配新资源")
		}
		assignment.node, assignment.username, assignment.key = req.NodeID, m.Username, m.SSHKey
		if req.PreviousTarget != "" {
			if err := req.clearReplaced(tx, id, actor); err != nil {
				return err
			}
		}
		if err := reserveNode(tx, id, req.ContainerChoice); err != nil {
			return err
		}
		var e error
		assignment.newWork, e = queueMemberWork(tx, id)
		if e != nil {
			return e
		}
		return platform.Audit(tx, actor, "member.container.request", id)
	})
	if err != nil {
		return memberAssignment{}, err
	}
	return assignment, nil
}

// archcheck:external GET /api/members/me/resources
// archcheck:external POST /api/members/me/retry
// archcheck:external POST /api/members/me/containers
func (h *memberPortal) memberPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return 0, nil, httpapi.NewError(401, "请提供本人资源令牌")
	}
	id, e := h.Members.ResourceTokenOwner(token)
	if e != nil {
		return 0, nil, e
	}
	switch {
	case r.URL.Path == "/api/members/me/resources" && r.Method == http.MethodGet:
		v, err := h.memberResources(id)
		return 200, v, err
	case r.URL.Path == "/api/members/me/retry" && r.Method == http.MethodPost:
		return h.dispatchMemberResource(w, r, id, "retry", false, id)
	case r.URL.Path == "/api/members/me/containers" && r.Method == http.MethodPost:
		return h.dispatchMemberResource(w, r, id, "containers", false, id)
	default:
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
}

func memberAdminRoute(path string) (string, string, bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/api/members/"), "/")
	if strings.HasPrefix(path, "/api/members/") && len(parts) <= 2 && identifier.MatchString(parts[0]) {
		a := ""
		if len(parts) == 2 {
			a = parts[1]
		}
		return parts[0], a, true
	}
	return "", "", false
}
