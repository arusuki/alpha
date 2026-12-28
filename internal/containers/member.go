package containers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
	"project-alpha/internal/sshkeys"
)

type memberManager struct {
	db        *platform.Database
	docker    *dockerClient
	ops       *operations
	lifecycle *containerLifecycle
	services  *nodeServices
}

type memberPlan struct {
	raw      string
	Request  CreateRequest `json:"request"`
	Endpoint string        `json:"endpoint"`
	Daemon   string        `json:"daemon"`
	Gate     string        `json:"gate"`
	BaseDir  string        `json:"base_dir"`
}

func loadMemberPlan(db *sql.DB, id string) (memberPlan, error) {
	var p memberPlan
	raw, err := platform.MemberPlan(db, id)
	if err != nil {
		return p, err
	}
	if raw != "" {
		err = json.Unmarshal([]byte(raw), &p)
		p.raw = raw
		if err == nil && (p.Request.Name != "alpha-"+id || p.Endpoint == "" || p.Daemon == "" || p.Gate == "" || !cleanPath(p.BaseDir)) {
			err = fmt.Errorf("成员创建计划不完整，已保留原记录")
		}
	}
	return p, err
}

func saveMemberPlan(db *platform.Database, previous string, p memberPlan) error {
	p.Request.Password = "" // Secrets are supplied again by control on retry.
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return db.Transaction(func(tx *sql.Tx) error {
		return platform.SaveMemberPlan(tx, p.Request.MemberID, p.Request.Owner, previous, string(raw))
	})
}

func (h *containerLifecycle) installMemberKey(ctx context.Context, r Record, id, key string) error {
	value, err := sshkeys.Rewrite(nil, id, key)
	if err != nil {
		return err
	}
	// The file is inside this member's dedicated container. Refuse links and use
	// stdin for key material. The live file is replaced atomically before sshd opens.
	script := `set -eu; test ! -L /root/.ssh; mkdir -p /root/.ssh; chmod 700 /root/.ssh; test ! -L /root/.ssh/authorized_keys; umask 077; target=/root/.ssh/authorized_keys; tmp=/root/.ssh/.alpha-key; test ! -L "$tmp"; touch "$target"; awk -v m="$1" '$0 != "# " m && $NF != m' "$target" > "$tmp"; cat >> "$tmp"; chmod 600 "$tmp"; mv "$tmp" "$target"`
	_, err = h.docker.run(ctx, r.Endpoint, []string{"exec", "-i", r.ID, "/bin/sh", "-c", script, "sh", sshkeys.Marker(id)}, string(value))
	return err
}

type memberRequest struct {
	Password      string `json:"password"`
	Mode          string `json:"mode"`
	ContainerID   string `json:"container_id"`
	ExpectedOwner string `json:"expected_owner"`
	Username      string `json:"username"`
	SSHKey        string `json:"ssh_public_key"`
}

func validAssignment(mode, target string) bool {
	return mode == "create" && target == "" || mode == "adopt" && fullID.MatchString(target)
}

func (h *memberManager) dispatch(w http.ResponseWriter, r *http.Request, u platform.User, id string) (int, any, error) {
	if u.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
	}
	if !sshkeys.ID.MatchString(id) {
		return 0, nil, httpapi.NewError(400, "使用者 ID 无效")
	}
	var req memberRequest
	if err := httpapi.DecodeBody(w, r, &req); err != nil {
		return 0, nil, err
	}
	if r.Method != "PUT" && r.Method != "DELETE" && r.Method != "PATCH" {
		return 0, nil, httpapi.NewError(405, "不支持该方法")
	}
	if !validOwner(req.Username) {
		return containerConflict(fmt.Errorf("使用者标识无效"))
	}
	if r.Method != "PUT" {
		if err := h.changeAccess(r.Context(), req, id, u.Username, r.Method == "DELETE"); err != nil {
			if err == errBusy {
				return 0, nil, httpapi.NewError(http.StatusLocked, err.Error())
			}
			return containerConflict(err)
		}
		return 200, map[string]bool{"ok": true}, nil
	}
	if !validAssignment(req.Mode, req.ContainerID) {
		return containerConflict(fmt.Errorf("请选择新建或领养，领养须提供完整容器 ID"))
	}
	if err := httpapi.ValidateMemberPassword(req.Password); err != nil {
		return 0, nil, err
	}
	var err error
	req.SSHKey, err = sshkeys.NormalizeList(req.SSHKey)
	if err != nil {
		return containerConflict(err)
	}
	op := &operation{node: true}
	if !h.ops.try(op) {
		return 0, nil, httpapi.NewError(http.StatusLocked, errBusy.Error())
	}
	defer h.ops.done(op)
	cfg, err := loadConfig(h.db)
	if err != nil {
		return containerConflict(err)
	}
	if err = h.db.ReserveMemberSlot(id, req.Username, req.Mode, req.ContainerID); err != nil {
		if platform.IsConstraint(err) {
			return containerConflict(fmt.Errorf("容器已领养或该使用者在此 node 已有分配"))
		}
		return containerConflict(err)
	}
	if req.Mode == "adopt" {
		return h.adoptMember(r.Context(), cfg, id, req.Username, req.SSHKey, req.ContainerID, req.ExpectedOwner, u.Username)
	}
	plan, err := loadMemberPlan(h.db.SQL, id)
	if err != nil {
		return containerConflict(err)
	}
	return h.createMember(r.Context(), req, cfg, plan, id, u.Username)
}

func (h *memberManager) changeAccess(ctx context.Context, req memberRequest, id, actor string, remove bool) error {
	op := &operation{member: id}
	target, err := h.reserveOwner(op, req.Username)
	if err != nil {
		return err
	}
	defer h.ops.done(op)
	deleted, err := platform.MemberDeleted(h.db.SQL, id, req.Username)
	if err != nil {
		return err
	}
	if deleted {
		if !remove {
			return fmt.Errorf("该使用者已删除，不能修改公钥")
		}
		return nil
	}
	keys := ""
	if remove {
		if err := h.services.checkOwnerMounts(req.Username); err != nil {
			return err
		}
		if target.ID != "" {
			missing, err := h.missingMemberContainer(ctx, target)
			if err != nil {
				return err
			}
			if missing != nil {
				return releaseMember(h.db, id, req.Username, actor, missing)
			}
		}
	} else {
		keys, err = sshkeys.NormalizeList(req.SSHKey)
		if err != nil {
			return err
		}
	}
	if target.ID != "" {
		c, err := h.docker.verify(ctx, target)
		if err != nil {
			return err
		}
		if !c.State.Running {
			return fmt.Errorf("容器 %s 已停止，请启动后重试公钥同步或删除", target.Name)
		}
		if err := h.lifecycle.installMemberKey(ctx, target, id, keys); err != nil {
			return err
		}
	}
	if !remove {
		return nil
	}
	return releaseMember(h.db, id, req.Username, actor, nil)
}

// Settings may already have drifted. Keep them stable during the check,
// but only the recorded daemon can establish absence.
func (h *memberManager) missingMemberContainer(ctx context.Context, target Record) (*platform.MissingMemberClaim, error) {
	configured, err := platform.ContainerEndpoint(h.db.SQL)
	if err != nil {
		return nil, err
	}
	if !fullID.MatchString(target.ID) {
		return nil, fmt.Errorf("容器 ID 不完整，请先核对原记录")
	}
	if err := platform.ValidateContainerEndpoint(target.Endpoint); err != nil {
		return nil, err
	}
	if err := h.docker.verifyDaemon(ctx, target); err != nil {
		return nil, err
	}
	raw, err := h.docker.run(ctx, target.Endpoint, []string{"ps", "--all", "--no-trunc", "--format", "{{.ID}} {{.Names}}"}, "")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(raw) {
		fields := strings.Fields(line)
		if len(fields) != 2 || !fullID.MatchString(fields[0]) {
			return nil, fmt.Errorf("Docker 容器列表缺少完整 ID 或名称，无法回收")
		}
		if fields[0] == target.ID {
			return nil, nil
		}
		if fields[1] == target.Name {
			return nil, fmt.Errorf("存在同名但 ID 不同的容器 %s，请先核对", target.Name)
		}
	}
	if err := h.docker.verifyDaemon(ctx, target); err != nil {
		return nil, err
	}
	return &platform.MissingMemberClaim{Container: target, ConfiguredEndpoint: configured}, nil
}

func (h *memberManager) recover(ctx context.Context, plan memberPlan, id, owner, actor string) (Record, error) {
	if plan.Endpoint != "" {
		if plan.Request.Owner != owner {
			return Record{}, fmt.Errorf("成员创建计划的归属已变化")
		}
		daemon, e := h.docker.daemon(ctx, plan.Endpoint)
		if e != nil {
			return Record{}, e
		}
		if daemon != plan.Daemon {
			return Record{}, fmt.Errorf("Docker daemon 身份改变，不能重试或回收")
		}
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return Record{}, err
	}
	var record Record
	for _, v := range records {
		if v.Name == "alpha-"+id {
			record = v
		} else if v.Owner == owner {
			return Record{}, fmt.Errorf("该使用者在此 node 已有容器 %s", v.Name)
		}
	}
	if record.ID != "" && (plan.Endpoint == "" || record.Owner != owner || record.Endpoint != plan.Endpoint || record.Daemon != plan.Daemon) {
		return Record{}, fmt.Errorf("同名管理容器不属于本次分配，拒绝操作")
	}
	// Recover the narrow window between Docker create and saving the management row.
	if record.ID == "" && plan.Endpoint != "" {
		ids, e := h.docker.run(ctx, plan.Endpoint, []string{"ps", "-aq", "--no-trunc"}, "")
		if e != nil {
			return Record{}, e
		}
		for _, cid := range strings.Fields(ids) {
			c, e := h.docker.inspect(ctx, plan.Endpoint, cid)
			if e != nil {
				return Record{}, e
			}
			if strings.TrimPrefix(c.Name, "/") != plan.Request.Name {
				continue
			}
			if err := checkMemberContainer(c, plan, id); err != nil {
				return Record{}, err
			}
			record = Record{ID: c.ID, Endpoint: plan.Endpoint, Daemon: plan.Daemon, Name: plan.Request.Name, Owner: owner, Spec: Spec{Image: plan.Request.Image, Network: plan.Request.Network, Port: plan.Request.Port, GPUs: plan.Request.GPUs, LocalProxy: plan.Request.LocalProxy, BaseDir: plan.BaseDir}, Fingerprint: c.Fingerprint(), Origin: "create", Gate: plan.Gate}
			return record, saveManaged(h.db, record, actor, id)
		}
	}
	return record, nil
}

func (h *memberManager) createMember(ctx context.Context, req memberRequest, cfg Config, plan memberPlan, id, actor string) (int, any, error) {
	if plan.Endpoint != "" && plan.Endpoint != cfg.Endpoint {
		return containerConflict(fmt.Errorf("Docker endpoint 与成员创建计划不一致，请先恢复原端点后重试"))
	}
	record, err := h.recover(ctx, plan, id, req.Username, actor)
	if err != nil {
		return containerConflict(err)
	}
	if record.ID == "" {
		next := CreateRequest{Name: "alpha-" + id, Owner: req.Username}
		if plan.Endpoint != "" {
			next = plan.Request
			next.previous = &plan
			next.Port = 0
			next.Image = cfg.Image
			cfg.BaseDir = plan.BaseDir
		}
		next.MemberID = id
		next.SSHKey = req.SSHKey
		next.Password = req.Password
		value, e := h.lifecycle.create(ctx, cfg, next, actor)
		if e != nil {
			return containerConflict(e)
		}
		delete(value, "password")
		value["ssh_host"] = cfg.SSHHost
		return 200, h.services.containerServiceResult(ctx, value["id"].(string), value), nil
	}
	c, err := h.docker.verify(ctx, record)
	if err != nil {
		return containerConflict(err)
	}
	if err = checkMemberContainer(c, plan, id); err != nil {
		return containerConflict(err)
	}
	if !record.Initialized {
		if !c.State.Running {
			if _, err = h.docker.run(ctx, record.Endpoint, []string{"start", record.ID}, ""); err != nil {
				return containerConflict(err)
			}
		}
		if err = h.lifecycle.installMemberKey(ctx, record, id, req.SSHKey); err != nil {
			return containerConflict(err)
		}
		if err = h.lifecycle.initialize(ctx, record, req.Password, actor); err != nil {
			return containerConflict(err)
		}
	}
	return 200, h.services.containerServiceResult(ctx, record.ID, map[string]any{"id": record.ID, "name": record.Name, "port": record.Spec.Port, "ssh_host": cfg.SSHHost}), nil
}

// Recovery must not legitimize an unrelated or externally reconfigured container.
func checkMemberContainer(c inspection, p memberPlan, id string) error {
	bad := fmt.Errorf("容器身份或配置与成员创建计划不符，拒绝接管或初始化")
	if c.Config.Labels["project-alpha.member"] != id || c.Config.Labels["project-alpha.owner"] != p.Request.Owner || c.Config.Image != p.Request.Image || c.HostConfig.NetworkMode != p.Request.Network || !strings.Contains(strings.Join(c.Config.Cmd, " "), p.Gate) || len(c.Mounts) != 3 {
		return bad
	}
	if p.Request.Network == "bridge" {
		bindings := c.HostConfig.PortBindings["22/tcp"]
		if len(bindings) != 1 || bindings[0].HostPort != fmt.Sprint(p.Request.Port) {
			return bad
		}
	}
	expected := map[string]string{"/workspace": filepath.Join(p.BaseDir, p.Request.Name, "workspace"), "/home": filepath.Join(p.BaseDir, p.Request.Name, "home"), "/data": filepath.Join(p.BaseDir, "data")}
	for _, m := range c.Mounts {
		if m.Type != "bind" || !m.RW || expected[m.Destination] != m.Source {
			return bad
		}
		delete(expected, m.Destination)
	}
	if len(expected) != 0 {
		return bad
	}
	return nil
}
