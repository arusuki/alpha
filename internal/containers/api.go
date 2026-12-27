package containers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"

	link "project-alpha/internal/interconnect"
)

type Handler struct {
	db          *platform.Database
	docker      *dockerClient
	ops         *operations
	lifecycle   *containerLifecycle
	members     *memberManager
	services    *nodeServices
	links       *linkManager
	permissions nodePermissions
}

func NewHandler(db *platform.Database) *Handler {
	docker := &dockerClient{run: runDocker}
	ops := &operations{active: make(map[*operation]bool), waiting: make(map[*operation]bool), changed: make(chan struct{})}
	services := &nodeServices{db: db, docker: docker, ops: ops, serviceRun: runServiceDocker, readControl: readServiceControl, writeControl: writeServiceControl}
	lifecycle := &containerLifecycle{db: db, docker: docker, ops: ops, services: services}
	return &Handler{
		db: db, docker: docker, ops: ops, services: services, lifecycle: lifecycle,
		members:     &memberManager{db: db, docker: docker, ops: ops, lifecycle: lifecycle, services: services},
		permissions: nodePermissions{db: db, docker: docker, sudo: "/usr/bin/sudo"},
		links:       &linkManager{db: db, docker: docker, ops: ops, helper: runLinkHelper, wake: make(chan struct{}, 1)},
	}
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
		return h.links.dispatch(w, r, user)
	}
	path := r.URL.Path
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	bounded := r.WithContext(ctx)
	if strings.HasPrefix(path, httpapi.MemberContainerPrefix) {
		id := strings.TrimPrefix(path, httpapi.MemberContainerPrefix)
		if memberID, ok := strings.CutSuffix(id, "/password"); ok {
			return h.members.resetMemberPassword(w, bounded, user, memberID)
		}
		if memberID, ok := strings.CutSuffix(id, "/reselect"); ok {
			return h.members.reselect(w, bounded, user, memberID)
		}
		return h.members.dispatch(w, bounded, user, id)
	}
	if path == httpapi.OwnersPath && r.Method == "PUT" {
		return h.lifecycle.assignOwner(w, bounded, user)
	}
	parts := strings.Split(strings.TrimPrefix(path, "/api/containers/"), "/")
	if len(parts) == 2 && fullID.MatchString(parts[0]) && r.Method == "POST" {
		return h.lifecycle.action(w, bounded, user, parts[0], parts[1])
	}
	if path == servicesPath || strings.HasPrefix(path, servicesPath+"/") {
		return h.services.dispatchServices(w, r, user)
	}
	if r.Method != "GET" {
		op := &operation{node: true, settings: path == "/api/containers/settings"}
		if !h.ops.try(op) {
			return containerConflict(errBusy)
		}
		defer h.ops.done(op)
	}
	cfg, err := loadConfig(h.db)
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
		return h.permissions.dispatch(w, bounded, user, cfg)
	}
	if path == "/api/containers/settings" {
		return h.lifecycle.settings(w, bounded, user, cfg)
	}
	if path == httpapi.ContainersPath {
		return h.lifecycle.collection(w, bounded, user, cfg)
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

type containerLifecycle struct {
	db       *platform.Database
	docker   *dockerClient
	ops      *operations
	services *nodeServices
}

func (h *containerLifecycle) settings(w http.ResponseWriter, r *http.Request, user platform.User, cfg Config) (int, any, error) {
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
		records, e := platform.ManagedContainers(h.db.SQL)
		if e != nil {
			return containerConflict(e)
		}
		if len(records) > 0 && next.Endpoint != cfg.Endpoint {
			return containerConflict(fmt.Errorf("已有容器管理记录，不能切换 Docker endpoint；请先解除所有接管"))
		}
		err = h.db.Transaction(func(tx *sql.Tx) error {
			raw, _ := json.Marshal(next)
			if e := platform.SetContainerSettings(tx, string(raw)); e != nil {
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

func (h *containerLifecycle) collection(w http.ResponseWriter, r *http.Request, user platform.User, cfg Config) (int, any, error) {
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
		return 201, h.services.containerServiceResult(ctx, value["id"].(string), value), nil
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (h *containerLifecycle) action(w http.ResponseWriter, r *http.Request, user platform.User, id, action string) (int, any, error) {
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
	records, e := platform.ManagedContainers(h.db.SQL)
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
			err := h.db.RemoveManaged(record, user.Username, "release")
			if err != nil {
				return containerConflict(err)
			}
			return 200, map[string]bool{"ok": true}, nil
		}
		c, e := h.docker.verify(ctx, record)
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

func (h *containerLifecycle) checkRemoval(record Record, confirm string) error {
	if confirm != record.Name {
		return fmt.Errorf("请填写完整容器名 %s 确认操作", record.Name)
	}
	if err := platform.CheckContainerRemoval(h.db.SQL, record.ID); err != nil {
		return err
	}
	var linked bool
	if err := h.db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM link_claims WHERE container=?)", record.ID).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return fmt.Errorf("请先退出容器互联")
	}
	return h.services.checkServiceMounts(record.ID)
}

func (h *containerLifecycle) initializeRecord(ctx context.Context, record Record, running bool, requested, actor string) (int, any, error) {
	if record.Initialized || record.Gate == "" {
		return containerConflict(fmt.Errorf("此容器不需要初始化"))
	}
	pass, e := password(requested)
	if e != nil {
		return containerConflict(e)
	}
	if !running {
		if _, e = h.docker.run(ctx, record.Endpoint, []string{"start", record.ID}, ""); e != nil {
			return containerConflict(e)
		}
	}
	if e = h.initialize(ctx, record, pass, actor); e != nil {
		return containerConflict(e)
	}
	return 200, h.services.containerServiceResult(ctx, record.ID, map[string]any{"password": pass, "port": record.Spec.Port, "name": record.Name}), nil
}

func (h *containerLifecycle) changeContainer(ctx context.Context, record Record, c inspection, action, actor string) (int, any, error) {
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
	if _, err = h.docker.run(ctx, record.Endpoint, args, ""); err != nil {
		return containerConflict(err)
	}
	if action == "delete" {
		err = h.db.RemoveManaged(record, actor, action)
	} else {
		err = h.db.Audit(actor, "container."+action, record.Name+" ("+record.ID+")")
	}
	if err != nil {
		return containerConflict(fmt.Errorf("Docker 操作已完成，但管理记录/审计写入失败，请刷新核对: %w", err))
	}
	if action == "start" || action == "restart" {
		return 200, h.services.containerServiceResult(ctx, record.ID, map[string]any{"ok": true}), nil
	}
	return 200, map[string]bool{"ok": true}, nil
}

func (h *containerLifecycle) list(ctx context.Context, cfg Config) (any, error) {
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return nil, err
	}
	daemon, err := h.docker.daemon(ctx, cfg.Endpoint)
	if err != nil {
		message := dockerUnavailable(err)
		for i := range records {
			records[i].Error = message
		}
		return map[string]any{"managed": records, "error": message}, nil
	}
	for i := range records {
		record := &records[i]
		if record.Endpoint != cfg.Endpoint || record.Daemon != daemon {
			record.Error = "Docker endpoint 或 daemon 身份不匹配"
			continue
		}
		c, e := h.docker.inspect(ctx, record.Endpoint, record.ID)
		if e != nil {
			record.Error = "无法核实原容器，请检查其是否仍存在以及 Docker 是否允许读取详情"
			continue
		}
		record.State = c.State.Status
		if !c.MatchesFingerprint(record.Fingerprint) {
			record.Error = "容器配置已在平台外修改，请解除接管后用命令行重新导入"
		}
	}
	return map[string]any{"managed": records, "ssh_host": cfg.SSHHost, "proxy_jump": cfg.ProxyJump}, nil
}
