package containers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"

	link "project-alpha/internal/interconnect"
)

type linkManager struct {
	db       *platform.Database
	docker   *dockerClient
	ops      *operations
	helper   func(context.Context, link.Request) (link.Status, error)
	wake     chan struct{}
	applying atomic.Int64

	mu             sync.Mutex
	busy           chan struct{}
	activeRevision int64
	stopEvents     context.CancelFunc
}

// Recovery reserves the slot before loading the desired revision.
func (h *linkManager) acquire(ctx context.Context, revision int64) error {
	for {
		if ctx.Err() != nil {
			return httpapi.NewError(503, "配置请求已中断，等待重新确认执行结果")
		}
		h.mu.Lock()
		done := h.busy
		if done == nil {
			h.busy = make(chan struct{})
			h.activeRevision = revision
			h.mu.Unlock()
			return nil
		}
		duplicate := revision != 0 && h.activeRevision == revision
		h.mu.Unlock()
		if duplicate {
			return httpapi.NewError(503, "worker 正在应用该配置版本，等待执行结果确认")
		}
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}

func (h *linkManager) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.busy)
	h.busy = nil
	h.activeRevision = 0
}

func (h *linkManager) stopWatcher() {
	h.mu.Lock()
	stop := h.stopEvents
	h.stopEvents = nil
	h.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func runLinkHelper(ctx context.Context, req link.Request) (link.Status, error) {
	var status link.Status
	body, err := json.Marshal(req)
	if err != nil {
		return status, err
	}
	cmd := exec.CommandContext(ctx, "sudo", "-n", "--", link.Helper)
	cmd.Stdin = bytes.NewReader(body)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil && ctx.Err() != nil {
		return status, fmt.Errorf("互联请求已取消或超时，请刷新状态确认结果: %w", ctx.Err())
	}
	if errors.Is(err, exec.ErrNotFound) {
		return status, &platform.MissingExecutable{Hint: "worker 找不到 sudo 命令，请管理员安装 sudo、检查服务的 PATH 并确认已执行 interconnect init", Err: err}
	}
	if err != nil {
		return status, fmt.Errorf("互联 helper 执行失败，请核对 interconnect init 和服务用户 sudo 权限: %w: %.800s", err, stderr.String())
	}
	if json.Unmarshal(out, &status) != nil || status.Protocol != link.Protocol {
		return status, fmt.Errorf("helper 协议不符，请管理员运行 interconnect init 更新")
	}
	return status, nil
}

type LinkCandidate struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Owner string `json:"owner"`
}

func (h *linkManager) candidates() ([]LinkCandidate, error) {
	cfg, err := loadConfig(h.db)
	if err != nil {
		return nil, err
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return nil, err
	}
	out := []LinkCandidate{}
	for _, r := range records {
		if r.Endpoint == cfg.Endpoint && r.Spec.Network == "bridge" {
			out = append(out, LinkCandidate{r.ID, r.Name, r.Owner})
		}
	}
	return out, nil
}

func (h *linkManager) verify(ctx context.Context, endpoints []link.Endpoint) error {
	cfg, err := loadConfig(h.db)
	if err != nil {
		return err
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return err
	}
	byID := map[string]Record{}
	for _, r := range records {
		byID[r.ID] = r
	}
	for _, e := range endpoints {
		r, ok := byID[e.Container]
		if !ok || r.Owner != e.Owner || r.Spec.Network != "bridge" || r.Endpoint != cfg.Endpoint {
			return fmt.Errorf("已接管的 bridge 容器身份或归属发生变化")
		}
		if _, err = h.docker.verify(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (h *linkManager) apply(ctx context.Context, c link.Config, actor string) (link.Status, error) {
	var status link.Status
	if err := c.Validate(); err != nil {
		return status, err
	}
	// This is process state, not a durable pending marker: after an
	// interruption the persisted intention must remain eligible for recovery.
	h.mu.Lock()
	h.activeRevision = c.Revision
	h.mu.Unlock()
	h.applying.Store(c.Revision)
	defer h.applying.Store(0)
	raw := httpapi.JSONText(c)
	err := h.db.Transaction(func(tx *sql.Tx) error {
		var rev int64
		var previous string
		if err := tx.QueryRow("SELECT desired,config FROM link_local WHERE id=1").Scan(&rev, &previous); err != nil {
			return err
		}
		if rev > c.Revision || rev == c.Revision && raw != previous {
			return fmt.Errorf("配置版本过期或相同版本内容不一致")
		}
		for _, e := range c.Local() {
			if _, err := tx.Exec("INSERT INTO link_claims(container) VALUES(?) ON CONFLICT DO NOTHING", e.Container); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE link_local SET desired=?,config=?,error='正在应用' WHERE id=1", c.Revision, raw); err != nil {
			return err
		}
		// Only one apply can own the slot. An older pending row
		// records an interruption between external effects and the final acknowledgement.
		if _, err := tx.Exec("UPDATE link_operations SET result='interrupted' WHERE result='pending'"); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO link_operations(revision,at,result) VALUES(?,?,'pending')", c.Revision, platform.Now()); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "interconnect.apply", fmt.Sprint(c.Revision))
	})
	if err != nil {
		return status, err
	}
	select {
	case h.wake <- struct{}{}:
	default:
	}
	req := link.Request{Operation: "guard", Config: c}
	_, err = h.helper(ctx, req)
	if err == nil {
		err = h.verify(ctx, c.Local())
	}
	if err == nil {
		req.Operation = "apply"
		status, err = h.helper(ctx, req)
		if err == nil && status.Applied != c.Revision {
			err = fmt.Errorf("helper 未确认配置版本")
		}
	}
	result := "applied"
	if err != nil {
		result = err.Error()
	}
	storeErr := h.db.Transaction(func(tx *sql.Tx) error {
		if _, e := tx.Exec("UPDATE link_operations SET result=? WHERE id=(SELECT max(id) FROM link_operations)", result); e != nil {
			return e
		}
		if err != nil {
			_, e := tx.Exec("UPDATE link_local SET error=? WHERE id=1", result)
			return e
		}
		if _, e := tx.Exec("DELETE FROM link_claims"); e != nil {
			return e
		}
		for _, endpoint := range c.Local() {
			if _, e := tx.Exec("INSERT INTO link_claims VALUES(?)", endpoint.Container); e != nil {
				return e
			}
		}
		_, e := tx.Exec("UPDATE link_local SET applied=?,error='' WHERE id=1", c.Revision)
		return e
	})
	if storeErr != nil {
		return status, storeErr
	}
	if err == nil && len(c.Local()) == 0 {
		h.stopWatcher()
	}
	return status, err
}

func (h *linkManager) dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "容器互联需要管理员权限")
	}
	id, err := h.db.CheckMode("worker")
	if err != nil {
		return 0, nil, err
	}
	if r.Method == "GET" {
		candidates, e := h.candidates()
		if e != nil {
			return 0, nil, e
		}
		var desired, applied int64
		var msg, raw string
		e = h.db.SQL.QueryRow("SELECT desired,applied,error,config FROM link_local").Scan(&desired, &applied, &msg, &raw)
		return 200, map[string]any{"candidates": candidates, "desired": desired, "applied": applied, "error": msg, "applying": h.applying.Load(), "config_digest": fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))}, e
	}
	if r.Method != "POST" {
		return 0, nil, httpapi.NewError(405, "方法无效")
	}
	var req link.Request
	if err = httpapi.DecodeBodyLimit(w, r, &req, 4<<20); err != nil {
		return 0, nil, err
	}
	if req.Config.Node != id || req.Config.Protocol != link.Protocol {
		return 0, nil, httpapi.NewError(409, "worker 身份或互联协议不匹配")
	}
	var result link.Status
	switch req.Operation {
	case "check", "probe":
		result, err = h.helper(r.Context(), req)
	case "apply":
		if err := req.Config.Validate(); err != nil {
			return 0, nil, httpapi.NewError(409, err.Error())
		}
		if err = h.acquire(r.Context(), req.Config.Revision); err != nil {
			return 0, nil, err
		}
		defer h.release()
		targets, loadErr := linkTargets(h.db.SQL, req.Config)
		if loadErr != nil {
			return 0, nil, loadErr
		}
		op := &operation{containers: targets}
		if h.ops.wait(r.Context(), op) != nil {
			return 0, nil, httpapi.NewError(503, "配置请求已中断，等待重新确认执行结果")
		}
		defer h.ops.done(op)
		if !req.Force {
			var desired, applied int64
			var saved, failure string
			if err = h.db.SQL.QueryRow("SELECT desired,applied,config,error FROM link_local WHERE id=1").Scan(&desired, &applied, &saved, &failure); err != nil {
				return 0, nil, err
			}
			// Another request can finish between the control's status read
			// and admission. Only the exact completed payload is idempotent.
			if desired == req.Config.Revision && applied == desired && failure == "" && saved == httpapi.JSONText(req.Config) {
				return 200, link.Status{Protocol: link.Protocol, Applied: applied}, nil
			}
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
		defer cancel()
		result, err = h.apply(ctx, req.Config, user.Username)
	default:
		return 0, nil, httpapi.NewError(400, "未知互联操作")
	}
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	return 200, result, nil
}

// The apply slot serializes revisions. A withdrawal also touches previously claimed
// endpoints, including claims left by an interrupted revision.
func linkTargets(db *sql.DB, c link.Config) ([]string, error) {
	rows, err := db.Query("SELECT container FROM link_claims")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for _, e := range c.Local() {
		ids = append(ids, e.Container)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

const linksInUse = "desired<>applied OR EXISTS(SELECT 1 FROM link_claims)"

// CheckLinkRemoval shares the recovery predicate, but a missing worker
// state row must never be interpreted as approval to uninstall.
func CheckLinkRemoval(db *sql.DB) error {
	var pending bool
	if err := db.QueryRow("SELECT " + linksInUse + " FROM link_local WHERE id=1").Scan(&pending); err != nil {
		return err
	}
	if pending {
		return fmt.Errorf("worker 仍有互联配置待清理")
	}
	return nil
}

func linkStored(db *sql.DB) (link.Config, error) {
	var c link.Config
	var raw string
	err := db.QueryRow("SELECT config FROM link_local WHERE id=1 AND (" + linksInUse + ")").Scan(&raw)
	if err == sql.ErrNoRows {
		return c, nil
	}
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &c)
	}
	return c, err
}

func (h *linkManager) restoreLinks(ctx context.Context, id, network, action string) {
	if h.acquire(ctx, 0) != nil {
		return
	}
	defer h.release()
	c, err := linkStored(h.db.SQL)
	if err != nil || c.Revision == 0 {
		return
	}
	changed := ""
	if id != "" || network != "" {
		for _, ep := range c.Local() {
			if id == ep.Container || network == ep.Network() {
				changed = ep.Container
				break
			}
		}
		if changed == "" {
			return
		}
	}
	targets, err := linkTargets(h.db.SQL, c)
	if err != nil {
		log.Printf("读取互联端点: %v", err)
		return
	}
	op := &operation{containers: targets}
	if h.ops.wait(ctx, op) != nil {
		return
	}
	defer h.ops.done(op)
	if changed != "" || action == "activate" {
		var applied int64
		var failure string
		if h.db.SQL.QueryRow("SELECT applied,error FROM link_local").Scan(&applied, &failure) == nil && applied == c.Revision && failure == "" {
			if status, e := h.helper(ctx, link.Request{Operation: "check", Config: c}); e == nil && status.Applied == c.Revision {
				return
			}
			if changed != "" && h.verify(ctx, c.Local()) == nil {
				status, e := h.helper(ctx, link.Request{Operation: "refresh", Config: c, Container: changed})
				if e == nil && status.Applied == c.Revision {
					return
				}
			}
		}
	}
	if _, err = h.apply(ctx, c, "worker-recovery"); err != nil && ctx.Err() == nil {
		log.Printf("互联恢复 %s: %v", action, err)
	}
}

// Subscribe only while the node has reserved endpoints. Retry subscriptions on
// disconnect and replay the persisted version before consuming missed events.
func (h *Handler) WatchLinks(ctx context.Context) {
	h.links.watch(ctx)
}

func (h *linkManager) watch(ctx context.Context) {
	reason := "startup"
	for ctx.Err() == nil {
		// Register cancellation under the same lock as the last endpoint's
		// withdrawal, including withdrawal racing subscription startup.
		watchCtx, stop := context.WithCancel(ctx)
		h.mu.Lock()
		c, err := linkStored(h.db.SQL)
		pending := c.Revision != 0
		if pending {
			h.stopEvents = stop
		}
		h.mu.Unlock()
		if err != nil {
			stop()
			return
		}
		if !pending {
			stop()
			select {
			case <-ctx.Done():
				return
			case <-h.wake:
				reason = "activate"
				continue
			}
		}
		since := fmt.Sprint(time.Now().Unix())
		h.restoreLinks(ctx, "", "", reason)
		reason = "reconnect"
		cfg, err := loadConfig(h.db)
		if err != nil {
			stop()
			return
		}
		if err := h.watchEvents(watchCtx, stop, cfg.Endpoint, since); err != nil && ctx.Err() == nil {
			log.Printf("Docker 事件订阅中断，将重新连接：%v", err)
		}
		h.mu.Lock()
		h.stopEvents = nil
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (h *linkManager) watchEvents(ctx context.Context, cancel context.CancelFunc, endpoint, since string) error {
	defer cancel()
	cmd := dockerCommand(ctx, endpoint, "events", "--since", since, "--format", "{{json .}}", "--filter", "type=container", "--filter", "type=network", "--filter", "event=start", "--filter", "event=die", "--filter", "event=destroy", "--filter", "event=connect", "--filter", "event=disconnect")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	scan := bufio.NewScanner(pipe)
	scan.Buffer(make([]byte, 64<<10), 1<<20)
	for scan.Scan() {
		var ev struct {
			Type, Action string
			Actor        struct {
				ID         string
				Attributes map[string]string
			}
		}
		if json.Unmarshal(scan.Bytes(), &ev) != nil {
			continue
		}
		id, network := ev.Actor.ID, ""
		if ev.Type == "network" {
			id = ev.Actor.Attributes["container"]
			network = ev.Actor.Attributes["name"]
		}
		if strings.TrimSpace(id+network) != "" {
			h.restoreLinks(ctx, id, network, ev.Action)
		}
	}
	scanErr := scan.Err()
	cancel()
	_ = cmd.Wait()
	return scanErr
}
