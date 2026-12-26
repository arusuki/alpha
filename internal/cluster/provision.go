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

func (h *memberWorkers) reserveRegistration(tx *sql.Tx, m members.Member) error {
	if err := h.Bastion.Reserve(tx, m); err != nil {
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

func (h *memberWorkers) pendingMember(id string) (*members.Identity, error) {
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

func (h *memberWorkers) provisionMember(ctx context.Context, id string) error {
	m, err := h.pendingMember(id)
	if err != nil || m == nil {
		return err
	}
	name, key, removing := m.Username, m.SSHKey, m.Status == "deleting"
	accessErr := h.Bastion.Apply(ctx, id, removing)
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
func (h *memberWorkers) applyMemberNode(ctx context.Context, id, nodeID, name, key string, removing bool) error {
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

func (h *memberWorkers) requestMemberNode(ctx context.Context, id, nodeID, name, key string, removing bool) (memberNodeResult, error) {
	method := "PUT"
	if removing {
		method = "DELETE"
	}
	var out memberNodeResult
	node, e := h.node(nodeID)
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

func (h *memberWorkers) memberResources(id string) (*memberResourceView, error) {
	v, err := h.readMemberResources(id)
	if err != nil {
		return nil, err
	}
	nodes := v.Nodes[:0]
	for _, n := range v.Nodes {
		if n.Allowed || n.State != "unallocated" {
			nodes = append(nodes, n)
		}
	}
	v.Nodes = nodes
	return v, nil
}

// Keep all node metadata until the caller can determine visibility. Status
// queries also discover administrator-assigned containers through inventory.
func (h *memberWorkers) readMemberResources(id string) (*memberResourceView, error) {
	member, err := members.ReadIdentity(h.DB.SQL, id)
	if err != nil {
		return nil, err
	}
	permissions, err := h.store.NodePermissions(id)
	if err != nil {
		return nil, err
	}
	a, err := h.Bastion.Access(id)
	if err != nil {
		return nil, err
	}
	rows, err := h.DB.SQL.Query(`SELECT n.id,n.name,COALESCE(a.state,'unallocated'),COALESCE(a.container_id,''),COALESCE(a.name,''),COALESCE(a.port,0),n.internal_ip,COALESCE(a.error,''),COALESCE(a.mode,''),COALESCE(a.target_id,''),COALESCE(k.state,''),COALESCE(k.error,'') FROM cluster_nodes n LEFT JOIN member_node_resources a ON a.node_id=n.id AND a.member_id=? LEFT JOIN member_key_sync k ON k.node_id=n.id AND k.member_id=? WHERE n.kind='worker' ORDER BY n.created_at,n.id`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	v := &memberResourceView{sshKey: member.SSHKey, MemberID: id, Status: member.Status, Access: a, Control: memberControlAccess{StatusURL: memberStatusURL(a)}, Nodes: []memberNodeResource{}}
	for rows.Next() {
		var n memberNodeResource
		if err = rows.Scan(&n.NodeID, &n.NodeName, &n.State, &n.ContainerID, &n.Name, &n.Port, &n.InternalIP, &n.Error, &n.Mode, &n.TargetID, &n.KeyState, &n.KeyError); err != nil {
			return nil, err
		}
		n.Allowed = permissions.Allows(n.NodeID)
		v.Nodes = append(v.Nodes, n)
	}
	return v, rows.Err()
}

func (h *memberProvision) dispatchMemberResource(w http.ResponseWriter, r *http.Request, id, action string, admin bool, actor string) (int, any, error) {
	if action == "resources" && r.Method == "GET" {
		v, e := h.memberResources(id)
		return 200, v, e
	}
	remove := admin && r.Method == "DELETE" && action == ""
	if r.Method != "POST" && !remove {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	var req members.ContainerChoice
	ctx, err := h.beginMemberRequest(w, r, id, &req)
	if err != nil {
		return 0, nil, err
	}
	code := http.StatusOK
	if action == "retry" {
		code = http.StatusAccepted
		defer h.wakeProvision()
	}
	defer h.endMember(id)
	member, err := members.ReadIdentity(h.DB.SQL, id)
	if err != nil {
		return 0, nil, err
	}
	if remove {
		if err := h.submit(ctx, memberJob{action: removeMember, id: id, actor: actor}); err != nil {
			return 0, nil, err
		}
		return 200, map[string]bool{"ok": true}, nil
	}
	if member.Status != "active" {
		return 0, nil, httpapi.NewError(409, "使用者正在删除，不能分配新资源")
	}
	switch {
	case action == "retry":
		err = h.submit(ctx, memberJob{action: retryResources, id: id, actor: actor})
	case admin && action == "token":
		token, err := h.Members.RotateResourceToken(id, actor)
		if err != nil {
			return 0, nil, err
		}
		return 200, map[string]string{"resource_token": token}, nil
	case action == "containers":
		err = h.submit(ctx, memberJob{action: assignContainer, id: id, actor: actor, choice: req})
	default:
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	if err != nil {
		return 0, nil, err
	}
	v, err := h.memberResources(id)
	return code, v, err
}

func (h *memberWorkers) retryMember(id, actor string) error {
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

func (h *memberWorkers) deleteMember(ctx context.Context, id, actor string) error {
	err := h.DB.Transaction(func(tx *sql.Tx) error {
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
	if err != nil {
		return err
	}
	if err := h.provisionMember(ctx, id); err != nil {
		return httpapi.NewError(409, "删除使用者未完成，请处理后重试: "+err.Error())
	}
	return nil
}

func (h *memberWorkers) checkContainerChoice(ctx context.Context, id string, req members.ContainerChoice) (bool, error) {
	if err := h.requireMemberNode(id, req.NodeID); err != nil {
		return false, err
	}
	if err := req.Validate(); err != nil {
		return false, err
	}
	n, e := h.node(req.NodeID)
	if e != nil {
		return false, e
	}
	if n.Kind != "worker" {
		return false, httpapi.NewError(400, "只能在 worker 节点创建容器")
	}
	var state, mode, target string
	e = h.DB.SQL.QueryRow("SELECT state,mode,target_id FROM member_node_resources WHERE member_id=? AND node_id=?", id, req.NodeID).Scan(&state, &mode, &target)
	if e == nil && (mode != req.Mode || target != req.ContainerID) {
		return false, httpapi.NewError(409, "此节点已有分配计划，请按原选择重试")
	}
	if e != nil && e != sql.ErrNoRows {
		return false, e
	}
	if state == "ready" {
		return true, nil
	}
	info, err := h.probe(ctx, n)
	if err == nil && (info.ID != n.ID || info.Protocol != Protocol) {
		return false, httpapi.NewError(409, "节点身份或协议已变化，请重新连接")
	}
	return false, err
}

func (h *memberWorkers) assignMemberContainer(ctx context.Context, id, actor string, req members.ContainerChoice) error {
	ready, err := h.checkContainerChoice(ctx, id, req)
	if err != nil || ready {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var name, key string
	var newWork bool
	err = h.DB.Transaction(func(tx *sql.Tx) error {
		m, err := members.Lookup(tx, id)
		if err != nil {
			return err
		}
		if m.Status != "active" {
			return httpapi.NewError(409, "使用者正在删除，不能分配新资源")
		}
		name, key = m.Username, m.SSHKey
		if err := reserveNode(tx, id, req); err != nil {
			return err
		}
		var e error
		newWork, e = queueMemberWork(tx, id)
		if e != nil {
			return e
		}
		return platform.Audit(tx, actor, "member.container.request", id)
	})
	if err != nil {
		return err
	}
	err = h.applyMemberNode(ctx, id, req.NodeID, name, key, false)
	// Do not acknowledge unrelated work that was already pending.
	if newWork && ctx.Err() == nil {
		err = errors.Join(err, finishMemberWork(h.DB, id, false))
	}
	return err
}

func (h *memberProvision) memberPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return 0, nil, httpapi.NewError(401, "请提供本人资源令牌")
	}
	id, e := h.Members.ResourceTokenOwner(token)
	if e != nil {
		return 0, nil, e
	}
	return h.dispatchMemberResource(w, r, id, strings.TrimPrefix(r.URL.Path, "/api/members/me/"), false, id)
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
