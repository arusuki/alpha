package containers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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

type Handler struct {
	linkHelper     func(context.Context, link.Request) (link.Status, error)
	linkWake       chan struct{}
	linkApplying   atomic.Int64
	stopLinkEvents context.CancelFunc // protected by linkMu
	db             *platform.Database
	dockerClient
	serviceRun        command
	mountControl      func(context.Context, ServiceConfig, []string) (string, error)
	linkMu            sync.Mutex
	ops               operations
	permissionCommand func(context.Context, string, ...string) *exec.Cmd
}

func NewHandler(db *platform.Database) *Handler {
	h := &Handler{linkHelper: runLinkHelper, linkWake: make(chan struct{}, 1), db: db, dockerClient: dockerClient{run: runDocker}, serviceRun: runServiceDocker, mountControl: callServiceControl}
	h.ops.active = make(map[*operation]bool)
	h.ops.waiting = make(map[*operation]bool)
	h.ops.changed = make(chan struct{})
	return h
}

func IsRoute(path string) bool {
	return path == httpapi.OwnersPath || path == httpapi.ContainersPath || strings.HasPrefix(path, "/api/containers/")
}

func containerConflict(err error) (int, any, error) {
	return 0, nil, httpapi.NewError(409, err.Error())
}

func (h *Handler) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if r.Method != "GET" && user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
	}
	if r.URL.Path == link.WorkerPath {
		return h.linkDispatch(w, r, user)
	}
	path := r.URL.Path
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	request := containerRequest{handler: h, writer: w, request: r.WithContext(ctx), user: user}
	if strings.HasPrefix(path, httpapi.MemberContainerPrefix) {
		id := strings.TrimPrefix(path, httpapi.MemberContainerPrefix)
		if memberID, ok := strings.CutSuffix(id, "/password"); ok {
			return h.resetMemberPassword(w, request.request, user, memberID)
		}
		return h.memberOperation(w, request.request, user, id)
	}
	if path == httpapi.OwnersPath && r.Method == "PUT" {
		return request.assignOwner()
	}
	parts := strings.Split(strings.TrimPrefix(path, "/api/containers/"), "/")
	if len(parts) == 2 && fullID.MatchString(parts[0]) && r.Method == "POST" {
		return request.action(parts[0], parts[1])
	}
	if r.Method != "GET" {
		op := &operation{node: true}
		if !h.ops.try(op) {
			return containerConflict(errBusy)
		}
		defer h.ops.done(op)
	}
	if path == servicesPath || strings.HasPrefix(path, servicesPath+"/") {
		return h.dispatchServices(w, r, user)
	}
	cfg, err := h.config()
	if err != nil {
		return containerConflict(err)
	}
	if path == "/api/containers/candidates" && r.Method == "GET" {
		if user.Role != "admin" {
			return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
		}
		value, err := candidates(h.db.SQL)
		return 200, value, err
	}
	if path == "/api/containers/permissions" {
		return h.permissions(w, r.WithContext(ctx), user, cfg)
	}
	if path == "/api/containers/settings" {
		return request.settings(cfg)
	}
	if path == httpapi.ContainersPath {
		return request.collection(cfg)
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

type containerRequest struct {
	handler *Handler
	writer  http.ResponseWriter
	request *http.Request
	user    platform.User
}

func (q containerRequest) settings(cfg Config) (int, any, error) {
	h, w, r, user := q.handler, q.writer, q.request, q.user
	var err error
	if user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
	}
	if r.Method == "GET" {
		return 200, cfg, nil
	}
	if r.Method == "PUT" {
		var next Config
		if err = httpapi.DecodeBody(w, r, &next); err != nil {
			return 0, nil, err
		}
		if err = next.validate(); err != nil {
			return containerConflict(err)
		}
		records, e := h.records()
		if e != nil {
			return containerConflict(e)
		}
		if len(records) > 0 && next.Endpoint != cfg.Endpoint {
			return containerConflict(fmt.Errorf("已有容器管理记录，不能切换 Docker endpoint；请先解除所有接管"))
		}
		err = h.db.Transaction(func(tx *sql.Tx) error {
			raw, _ := json.Marshal(next)
			if _, e := tx.Exec("UPDATE container_settings SET value=? WHERE id=1", string(raw)); e != nil {
				return e
			}
			return platform.Audit(tx, user.Username, "container.settings", "修改容器创建配置")
		})
		if err != nil {
			return containerConflict(err)
		}
		return 200, next, nil
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (q containerRequest) collection(cfg Config) (int, any, error) {
	h, w, r, user := q.handler, q.writer, q.request, q.user
	ctx := r.Context()
	if r.Method == "GET" {
		v, e := h.list(ctx, cfg)
		if e != nil {
			return containerConflict(e)
		}
		return 200, v, nil
	}
	if r.Method == "POST" {
		var req CreateRequest
		if err := httpapi.DecodeBody(w, r, &req); err != nil {
			return 0, nil, err
		}
		value, e := h.create(ctx, cfg, req, user.Username)
		if e != nil {
			return containerConflict(e)
		}
		return 201, h.containerServiceResult(ctx, value["id"].(string), value), nil
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (q containerRequest) action(id, action string) (int, any, error) {
	h, w, r, user := q.handler, q.writer, q.request, q.user
	ctx := r.Context()
	switch action {
	case "start", "stop", "restart", "delete", "release", "initialize":
	default:
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	var req struct {
		Confirm  string `json:"confirm"`
		Password string `json:"password"`
	}
	if err := httpapi.DecodeBody(w, r, &req); err != nil {
		return 0, nil, err
	}
	op := &operation{containers: []string{id}}
	if !h.ops.try(op) {
		return containerConflict(errBusy)
	}
	defer h.ops.done(op)
	records, e := h.records()
	if e != nil {
		return containerConflict(e)
	}
	for _, record := range records {
		if record.ID != id {
			continue
		}

		if action == "delete" || action == "release" {
			if err := h.checkRemoval(record, req.Confirm); err != nil {
				return containerConflict(err)
			}
		}
		if action == "release" { // Releasing a missing container never calls Docker.
			err := h.removeRecord(record, user.Username, "release")
			if err != nil {
				return containerConflict(err)
			}
			return 200, map[string]bool{"ok": true}, nil
		}
		c, e := h.verify(ctx, record)
		if e != nil {
			return containerConflict(e)
		}
		if action == "initialize" {
			return h.initializeRecord(ctx, record, c.State.Running, req.Password, user.Username)
		}
		return h.changeContainer(ctx, record, c, action, user.Username)
	}
	return 0, nil, httpapi.NewError(404, "容器未接管，不能执行管理操作")
}

func (h *Handler) checkRemoval(record Record, confirm string) error {
	if confirm != record.Name {
		return fmt.Errorf("请填写完整容器名 %s 确认操作", record.Name)
	}
	var linked bool
	if err := h.db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM link_claims WHERE container=?)", record.ID).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return fmt.Errorf("请先退出容器互联")
	}
	return h.checkServiceMounts(record.ID)
}

func (h *Handler) initializeRecord(ctx context.Context, record Record, running bool, requested, actor string) (int, any, error) {
	if record.Initialized || record.Gate == "" {
		return containerConflict(fmt.Errorf("此容器不需要初始化"))
	}
	pass, e := password(requested)
	if e != nil {
		return containerConflict(e)
	}
	if !running {
		if _, e = h.run(ctx, record.Endpoint, []string{"start", record.ID}, ""); e != nil {
			return containerConflict(e)
		}
	}
	if e = h.initialize(ctx, record, pass, actor); e != nil {
		return containerConflict(e)
	}
	return 200, h.containerServiceResult(ctx, record.ID, map[string]any{"password": pass, "port": record.Spec.Port, "name": record.Name}), nil
}

func (h *Handler) changeContainer(ctx context.Context, record Record, c inspection, action, actor string) (int, any, error) {
	var err error
	if !record.Initialized && action != "delete" && action != "stop" {
		return containerConflict(fmt.Errorf("容器尚未完成密码初始化，请先执行初始化"))
	}
	if c.State.Paused || c.State.Restarting || c.State.Dead {
		return containerConflict(fmt.Errorf("容器当前为 %s，请先在 Docker 中恢复正常状态", c.State.Status))
	}
	args := []string{action, record.ID}
	if action == "delete" {
		if c.State.Running {
			return containerConflict(fmt.Errorf("容器仍在运行，请先停止，再删除；不会强制删除"))
		}
		args = []string{"rm", record.ID}
	}
	if action == "stop" || action == "restart" {
		args = []string{action, "--time", "10", record.ID}
	}
	if _, err = h.run(ctx, record.Endpoint, args, ""); err != nil {
		return containerConflict(err)
	}
	if action == "delete" {
		err = h.removeRecord(record, actor, action)
	} else {
		err = platform.Audit(h.db.SQL, actor, "container."+action, record.Name+" ("+record.ID+")")
	}
	if err != nil {
		return containerConflict(fmt.Errorf("Docker 操作已完成，但管理记录/审计写入失败，请刷新核对: %w", err))
	}
	if action == "start" || action == "restart" {
		return 200, h.containerServiceResult(ctx, record.ID, map[string]any{"ok": true}), nil
	}
	return 200, map[string]bool{"ok": true}, nil
}

func (h *Handler) removeRecord(r Record, actor, action string) error {
	return h.db.Transaction(func(tx *sql.Tx) error {
		if action == "delete" {
			if _, err := tx.Exec("UPDATE member_container_slots SET container_id='' WHERE container_id=?", r.ID); err != nil {
				return err
			}
			if err := h.db.SetContainerOwner(tx, r.ID, ""); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM managed_containers WHERE id=?", r.ID); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "container."+action, r.Name+" ("+r.ID+")")
	})
}

func (h dockerClient) verify(ctx context.Context, r Record) (inspection, error) {
	daemon, err := h.daemon(ctx, r.Endpoint)
	if err != nil {
		return inspection{}, err
	}
	if daemon != r.Daemon {
		return inspection{}, fmt.Errorf("Docker daemon 身份改变，拒绝操作容器 %s", r.Name)
	}
	c, err := h.inspect(ctx, r.Endpoint, r.ID)
	if err != nil {
		return c, fmt.Errorf("无法核实原容器 %s（%s），不会使用同名容器替代: %w", r.Name, r.ID, err)
	}
	if !matchesFingerprint(c, r.Fingerprint) {
		return c, fmt.Errorf("容器 %s 配置已在平台外修改；请解除接管后用命令行重新导入", r.Name)
	}
	for _, m := range c.Mounts {
		if m.Type == "bind" {
			if err = directory(m.Source); err != nil {
				return c, err
			}
		}
	}
	return c, nil
}

func (h *Handler) list(ctx context.Context, cfg Config) (any, error) {
	records, err := h.records()
	if err != nil {
		return nil, err
	}
	daemon, err := h.daemon(ctx, cfg.Endpoint)
	if err != nil {
		for i := range records {
			records[i].Error = err.Error()
		}
		return map[string]any{"managed": records, "error": err.Error()}, nil
	}
	for i := range records {
		record := &records[i]
		if record.Endpoint != cfg.Endpoint || record.Daemon != daemon {
			record.Error = "Docker endpoint 或 daemon 身份不匹配"
			continue
		}
		c, e := h.inspect(ctx, record.Endpoint, record.ID)
		if e != nil {
			record.Error = e.Error()
			continue
		}
		record.State = c.State.Status
		if !matchesFingerprint(c, record.Fingerprint) {
			record.Error = "容器配置已在平台外修改，请解除接管后用命令行重新导入"
		}
	}
	return map[string]any{"managed": records, "ssh_host": cfg.SSHHost, "proxy_jump": cfg.ProxyJump}, nil
}
