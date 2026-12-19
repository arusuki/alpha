package cluster

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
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

type memberProvision struct {
	memberGates     sync.Map
	provisionWake   chan struct{}
	memberActions   chan *memberAction
	provisionCancel context.CancelFunc
	provisionDone   chan struct{}
}

func (h *Control) initProvision() error {
	h.Bastion = bastion.NewHandler(h.DB)
	h.Members.Options = h.registrationOptions
	h.Members.Reserve = func(tx *sql.Tx, m members.Member) error {
		if err := bastion.Reserve(tx, m); err != nil {
			return err
		}
		nodes, err := platform.Rows(tx, "SELECT id FROM cluster_nodes WHERE kind='worker'")
		if err != nil {
			return err
		}
		allowedCount := 0
		for _, n := range nodes {
			if m.NodePermissions.Allows(n["id"].(string)) {
				allowedCount++
			}
		}
		if allowedCount != len(m.Containers) {
			return httpapi.NewError(409, "请为每个授权节点选择领养、新建或暂不创建；节点列表有变化时请重新载入")
		}
		valid := map[string]bool{}
		for _, n := range nodes {
			valid[n["id"].(string)] = true
		}
		for _, choice := range m.Containers {
			if !valid[choice.NodeID] {
				return httpapi.NewError(400, "所选节点不存在或不是 worker")
			}
			if !m.NodePermissions.Allows(choice.NodeID) {
				return httpapi.NewError(403, "没有在此节点拥有容器的权限")
			}
			if choice.Mode == "skip" {
				continue
			}
			if err := reserveNode(tx, m.ID, choice); err != nil {
				return err
			}
		}
		return queueMemberWork(tx, m.ID)
	}
	h.provisionWake = make(chan struct{}, 1)
	h.memberActions = make(chan *memberAction)
	h.Members.Registered = func(m members.Member) { h.wakeProvision() }
	if err := h.DB.Transaction(resumeProvision); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.provisionCancel = cancel
	h.provisionDone = make(chan struct{})
	go h.provisionLoop(ctx)
	return nil
}

// Running and deleting are retryable. Preserve the recorded operation until
// the provisioner has checked the node and can record its outcome.
func resumeProvision(tx *sql.Tx) error {
	if err := bastion.RecoverInvites(tx); err != nil {
		return err
	}
	rows, err := platform.Rows(tx, "SELECT DISTINCT member_id FROM member_node_resources WHERE state IN ('running','deleting')")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := queueMemberWork(tx, row["member_id"].(string)); err != nil {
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

func (h *memberProvision) wakeProvision() {
	select {
	case h.provisionWake <- struct{}{}:
	default:
	}
}

func (h *Control) provisionLoop(ctx context.Context) {
	p := &h.memberProvision
	defer close(p.provisionDone)
	var work sync.WaitGroup
	defer work.Wait()
	work.Go(func() { processQueue(ctx, h, p.provisionWake) })
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-p.memberActions:
			work.Go(func() {
				run, cancel := context.WithCancel(job.ctx)
				stop := context.AfterFunc(ctx, cancel)
				defer stop()
				defer cancel()
				job.status, job.value, job.err = job.apply(run, h)
				close(job.done)
			})
		}
	}
}

func processQueue(ctx context.Context, h *Control, wake <-chan struct{}) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		rows, err := platform.Rows(h.DB.SQL, "SELECT member_id FROM member_work WHERE pending=1 ORDER BY member_id")
		if err != nil {
			log.Printf("member queue: %v", err)
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			id := row["member_id"].(string)
			if err := processMemberWork(ctx, h, id); err != nil {
				log.Printf("member resource %s: %v", id, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}

func queueMemberWork(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`INSERT INTO member_work(member_id,pending) VALUES(?,1)
 ON CONFLICT(member_id) DO UPDATE SET pending=1 WHERE pending=0`, id)
	return err
}

func processMemberWork(ctx context.Context, h *Control, id string) error {
	// A busy member stays queued. Continue with the other members instead of waiting.
	gate := h.memberGate(id)
	if !gate.TryLock() {
		return nil
	}
	defer gate.Unlock()
	var pending bool
	err := h.DB.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil || !pending {
		return err
	}
	return finishMemberWork(ctx, h, id)
}

func finishMemberWork(ctx context.Context, h *Control, id string) error {
	err := h.provisionMember(ctx, id)
	if ctx.Err() != nil {
		return err
	}
	_, doneErr := h.DB.SQL.Exec("UPDATE member_work SET pending=0 WHERE member_id=? AND pending=1", id)
	return errors.Join(err, doneErr)
}

func (h *Control) provisionMember(ctx context.Context, id string) error {
	var name, key, status string
	if err := h.DB.SQL.QueryRow("SELECT username,ssh_public_key,status FROM members WHERE id=?", id).Scan(&name, &key, &status); err != nil {
		if err == sql.ErrNoRows {
			// A queue snapshot may outlive a synchronous administrator deletion.
			return nil
		}
		return err
	}
	removing := status == "deleting"
	accessErr := h.Bastion.Apply(ctx, id, key, removing)
	rows, err := platform.Rows(h.DB.SQL, "SELECT node_id,state FROM member_node_resources WHERE member_id=?", id)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	var resultMu sync.Mutex
	problems := []error{accessErr}
	sem := make(chan struct{}, 8)
	for _, row := range rows {
		state := row["state"].(string)
		if !removing && state != "pending" && state != "running" || removing && state == "deleted" {
			continue
		}
		nodeID := row["node_id"].(string)
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if e := h.applyMemberNode(ctx, id, nodeID, name, key, removing); e != nil {
				log.Printf("member resource result: %v", e)
				resultMu.Lock()
				problems = append(problems, e)
				resultMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if !removing {
		problems = append(problems, h.syncMemberKeys(ctx, id, name, key))
	}
	if removing && errors.Join(problems...) == nil {
		return h.DB.Transaction(func(tx *sql.Tx) error {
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
			if _, e := tx.Exec("DELETE FROM members WHERE id=?", id); e != nil {
				return e
			}
			return platform.Audit(tx, "provisioner", "member.delete", name+" / "+id)
		})
	}
	return errors.Join(problems...)
}

// applyMemberNode runs under the member gate and persists the result before returning.
func (h *Control) applyMemberNode(ctx context.Context, id, nodeID, name, key string, removing bool) error {
	if !removing {
		if err := h.requireMemberNode(id, nodeID); err != nil {
			_, persistErr := h.DB.SQL.Exec("UPDATE member_node_resources SET state='failed',error=?,updated_at=? WHERE member_id=? AND node_id=? AND state IN ('pending','running')", err.Error(), platform.Now(), id, nodeID)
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
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return httpapi.NewError(409, "节点资源状态已变化，请刷新后重试")
	}
	out, callErr := requestMemberNode(ctx, h, id, nodeID, name, key, removing)
	switch {
	case callErr == nil && removing:
		_, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='deleted',updated_at=? WHERE member_id=? AND node_id=? AND state='deleting'", platform.Now(), id, nodeID)
	case callErr == nil:
		_, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='ready',container_id=?,name=?,port=?,updated_at=? WHERE member_id=? AND node_id=? AND state='running'", out.ID, out.Name, out.Port, platform.Now(), id, nodeID)
	case ctx.Err() == nil:
		_, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='failed',error=?,updated_at=? WHERE member_id=? AND node_id=? AND state IN ('running','deleting')", callErr.Error(), platform.Now(), id, nodeID)
	case !removing:
		_, err = h.DB.SQL.Exec("UPDATE member_node_resources SET state='pending',error=?,updated_at=? WHERE member_id=? AND node_id=? AND state='running'", callErr.Error(), platform.Now(), id, nodeID)
	default:
		_, err = h.DB.SQL.Exec("UPDATE member_node_resources SET error=?,updated_at=? WHERE member_id=? AND node_id=? AND state='deleting'", callErr.Error(), platform.Now(), id, nodeID)
	}
	return errors.Join(callErr, err)
}

type memberNodeResult struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Port int    `json:"port"`
	OK   bool   `json:"ok"`
}

func requestMemberNode(ctx context.Context, h *Control, id, nodeID, name, key string, removing bool) (memberNodeResult, error) {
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
		payload["password"], e = (&members.Store{Database: h.DB}).InitialPassword(id)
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

func memberID(db *sql.DB, value string) (string, error) {
	if len(value) != 64 {
		return "", httpapi.NewError(401, "请提供本人资源令牌")
	}
	digest := sha256.Sum256([]byte(value))
	var id string
	err := db.QueryRow("SELECT id FROM members WHERE resource_token_hash=? AND status='active'", hex.EncodeToString(digest[:])).Scan(&id)
	if err == sql.ErrNoRows {
		return "", httpapi.NewError(401, "资源令牌无效或使用者正在删除")
	}
	return id, err
}

func (h *Control) memberResources(id string) (*memberResourceView, error) {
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
func (h *Control) readMemberResources(id string) (*memberResourceView, error) {
	status, err := memberStatus(h.DB, id)
	if err != nil {
		return nil, err
	}
	permissions, err := members.ReadNodePermissions(h.DB.SQL, id)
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
	v := &memberResourceView{MemberID: id, Status: status, Access: a, Control: memberControlAccess{StatusURL: memberStatusURL(a)}, Nodes: []memberNodeResource{}}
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

func (h *Control) dispatchMemberResource(w http.ResponseWriter, r *http.Request, id, action string, admin bool, actor string) (int, any, error) {
	if action == "resources" && r.Method == "GET" {
		v, e := h.memberResources(id)
		return 200, v, e
	}
	remove := admin && r.Method == "DELETE" && action == ""
	if r.Method != "POST" && !remove {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	var req members.ContainerChoice
	if e := httpapi.DecodeBody(w, r, &req); e != nil {
		return 0, nil, e
	}
	return h.submit(r.Context(), memberAction{id: id, action: action, actor: actor, admin: admin, remove: remove, choice: req})
}

type memberAction struct {
	ctx               context.Context
	id, action, actor string
	admin, remove     bool
	choice            members.ContainerChoice
	keys              *string
	done              chan struct{}
	status            int
	value             any
	err               error
}

func (h *memberProvision) submit(ctx context.Context, job memberAction) (int, any, error) {
	job.ctx = ctx
	job.done = make(chan struct{})
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-h.provisionDone:
		return 0, nil, httpapi.NewError(503, "总控正在关闭")
	case h.memberActions <- &job:
	}
	<-job.done
	return job.status, job.value, job.err
}

func (job *memberAction) apply(ctx context.Context, h *Control) (int, any, error) {
	id, action, actor := job.id, job.action, job.actor
	admin, remove, req := job.admin, job.remove, job.choice
	gate := h.memberGate(id)
	if !gate.TryLock() {
		return 0, nil, httpapi.NewError(409, "资源分配正在执行，请稍后查询或重试")
	}
	defer gate.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if job.keys != nil {
		return updateMemberKeys(h, id, *job.keys)
	}
	status, err := memberStatus(h.DB, id)
	if err != nil {
		return 0, nil, err
	}
	if admin && action == "token" && status == "active" {
		return rotateMemberToken(h, id, actor)
	}
	if !remove && status != "active" {
		return 0, nil, httpapi.NewError(409, "使用者正在删除，不能分配新资源")
	}
	if !remove && action != "retry" && action != "containers" {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	if action == "containers" {
		ready, err := checkContainerChoice(ctx, h, id, req)
		if err != nil {
			return 0, nil, err
		}
		if ready {
			v, e := h.memberResources(id)
			return 200, v, e
		}
	}
	err = h.DB.Transaction(func(tx *sql.Tx) error {
		if remove {
			var linked bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM link_endpoints WHERE owner=(SELECT username FROM members WHERE id=?))", id).Scan(&linked); err != nil {
				return err
			}
			if linked {
				return httpapi.NewError(409, "请先退出使用者的互联端点")
			}
			if _, e := tx.Exec("UPDATE members SET status='deleting' WHERE id=? AND status IN ('active','deleting')", id); e != nil {
				return e
			}
			// Include every worker: manually created/imported containers may have
			// this owner without a member provisioning slot on that worker.
			nodes, err := platform.Rows(tx, "SELECT id FROM cluster_nodes WHERE kind='worker'")
			if err != nil {
				return err
			}
			for _, node := range nodes {
				if err = reserveNode(tx, id, members.ContainerChoice{NodeID: node["id"].(string), Mode: "create"}); err != nil {
					return err
				}
			}
		} else {
			if action == "retry" {
				req = members.ContainerChoice{}
			}
			if err := reserveNode(tx, id, req); err != nil {
				return err
			}
		}
		if e := queueMemberWork(tx, id); e != nil {
			return e
		}
		event := "member.resources.retry"
		if remove {
			event = "member.delete.request"
		}
		return platform.Audit(tx, actor, event, id)
	})
	if err != nil {
		return 0, nil, err
	}
	if remove {
		if err := finishMemberWork(ctx, h, id); err != nil {
			return 0, nil, httpapi.NewError(409, "删除使用者未完成，请处理后重试: "+err.Error())
		}
		return 200, map[string]bool{"ok": true}, nil
	}
	if action == "containers" {
		return assignMemberContainer(ctx, h, id, req.NodeID)
	}
	h.wakeProvision()
	v, e := h.memberResources(id)
	return 202, v, e
}

func memberStatus(db *platform.Database, id string) (string, error) {
	var status string
	err := db.SQL.QueryRow("SELECT status FROM members WHERE id=?", id).Scan(&status)
	if err == sql.ErrNoRows {
		return "", httpapi.NewError(404, "使用者不存在")
	}
	return status, err
}

func rotateMemberToken(h *Control, id, actor string) (int, any, error) {
	token := platform.RandomHex(32)
	digest := sha256.Sum256([]byte(token))
	err := h.DB.Transaction(func(tx *sql.Tx) error {
		if _, e := tx.Exec("UPDATE members SET resource_token_hash=? WHERE id=?", hex.EncodeToString(digest[:]), id); e != nil {
			return e
		}
		return platform.Audit(tx, actor, "member.token.rotate", id)
	})
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]string{"resource_token": token}, nil
}

func checkContainerChoice(ctx context.Context, h *Control, id string, req members.ContainerChoice) (bool, error) {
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
	_, err := h.probe(ctx, n)
	return false, err
}

func assignMemberContainer(ctx context.Context, h *Control, id, nodeID string) (int, any, error) {
	// Keep the durable work marker until the queue visits it, so a process
	// interruption can recover this slot without creating another container.
	defer h.wakeProvision()
	var name, key string
	if err := h.DB.SQL.QueryRow("SELECT username,ssh_public_key FROM members WHERE id=?", id).Scan(&name, &key); err != nil {
		return 0, nil, err
	}
	if err := h.applyMemberNode(ctx, id, nodeID, name, key, false); err != nil {
		return 0, nil, err
	}
	v, e := h.memberResources(id)
	return 200, v, e
}

func (h *Control) memberPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return 0, nil, httpapi.NewError(401, "请提供本人资源令牌")
	}
	id, e := memberID(h.DB.SQL, token)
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

func (h *memberProvision) memberGate(id string) *sync.Mutex {
	v, _ := h.memberGates.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}
