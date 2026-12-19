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

type memberPlan struct {
	Request  CreateRequest `json:"request"`
	Endpoint string        `json:"endpoint"`
	Daemon   string        `json:"daemon"`
	Gate     string        `json:"gate"`
	BaseDir  string        `json:"base_dir"`
}

func loadMemberPlan(db *sql.DB, id string) (memberPlan, error) {
	var p memberPlan
	var raw string
	err := db.QueryRow("SELECT plan FROM member_container_slots WHERE member_id=?", id).Scan(&raw)
	if err != nil {
		return p, err
	}
	if raw != "" {
		err = json.Unmarshal([]byte(raw), &p)
	}
	return p, err
}

func saveMemberPlan(db *sql.DB, id string, p memberPlan) error {
	p.Request.Password = "" // Secrets are supplied again by control on retry.
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = db.Exec("UPDATE member_container_slots SET plan=? WHERE member_id=?", string(raw), id)
	return err
}

func (h dockerClient) installMemberKey(ctx context.Context, r Record, id, key string) error {
	value, err := sshkeys.Rewrite(nil, id, key)
	if err != nil {
		return err
	}
	// The file is inside this member's dedicated container. Refuse links and use
	// stdin for key material. The live file is replaced atomically before sshd opens.
	script := `set -eu; test ! -L /root/.ssh; mkdir -p /root/.ssh; chmod 700 /root/.ssh; test ! -L /root/.ssh/authorized_keys; umask 077; target=/root/.ssh/authorized_keys; tmp=/root/.ssh/.alpha-key; test ! -L "$tmp"; touch "$target"; awk -v m="$1" '$0 != "# " m && $NF != m' "$target" > "$tmp"; cat >> "$tmp"; chmod 600 "$tmp"; mv "$tmp" "$target"`
	_, err = h.run(ctx, r.Endpoint, []string{"exec", "-i", r.ID, "/bin/sh", "-c", script, "sh", sshkeys.Marker(id)}, string(value))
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

func (h *Handler) memberOperation(w http.ResponseWriter, r *http.Request, u platform.User, cfg Config, id string) (int, any, error) {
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
		if err := req.changeAccess(r.Context(), h, id, u.Username, r.Method == "DELETE"); err != nil {
			return containerConflict(err)
		}
		return 200, map[string]bool{"ok": true}, nil
	}
	if req.Mode != "create" && req.Mode != "adopt" || req.Mode == "create" && req.ContainerID != "" || req.Mode == "adopt" && !fullID.MatchString(req.ContainerID) {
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
	if err = req.reserve(h.db, id); err != nil {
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
	return req.create(r.Context(), h, cfg, plan, id, u.Username)
}

func memberDeleted(db *sql.DB, id, name string) (bool, error) {
	var owner string
	var deleted bool
	err := db.QueryRow("SELECT username,deleted FROM member_container_slots WHERE member_id=?", id).Scan(&owner, &deleted)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != name {
		return false, httpapi.NewError(409, "使用者身份不匹配")
	}
	return deleted, nil
}

func (req memberRequest) changeAccess(ctx context.Context, h *Handler, id, actor string, remove bool) error {
	deleted, err := memberDeleted(h.db.SQL, id, req.Username)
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
		var mounted bool
		if err := h.db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM node_service_mounts WHERE owner=?)", req.Username).Scan(&mounted); err != nil {
			return err
		}
		if mounted {
			return fmt.Errorf("请先在节点服务中取消此使用者的服务挂载，再回收资源")
		}
	} else {
		keys, err = sshkeys.NormalizeList(req.SSHKey)
		if err != nil {
			return err
		}
	}
	if err = h.syncOwnerKeys(ctx, req.Username, id, keys); err != nil {
		return err
	}
	if !remove {
		return nil
	}
	return h.db.Transaction(func(tx *sql.Tx) error {
		changed, err := tx.Exec("INSERT INTO member_container_slots(member_id,username,plan,deleted) VALUES(?,?,'',1) ON CONFLICT(member_id) DO UPDATE SET deleted=1 WHERE username=excluded.username AND deleted=0", id, req.Username)
		if err != nil {
			return err
		}
		count, err := changed.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("使用者资源已变更，请重试")
		}
		if h.UnassignOwner != nil {
			if err = h.UnassignOwner(tx, req.Username); err != nil {
				return err
			}
		} else if _, err = tx.Exec("UPDATE managed_containers SET owner='' WHERE owner=?", req.Username); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "member.containers.unassign", req.Username+" / "+id)
	})
}

func (req memberRequest) reserve(db *platform.Database, id string) error {
	return db.Transaction(func(tx *sql.Tx) error {
		// Validate the target and reserve it together; rejected unmanaged targets
		// must not leave a slot that blocks this member's later choice.
		if req.Mode == "adopt" {
			var exists bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM managed_containers WHERE id=?)", req.ContainerID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("容器未接管，请先通过 CLI 导入")
			}
		}
		_, err := tx.Exec("INSERT INTO member_container_slots(member_id,username,plan,deleted,mode,container_id) VALUES(?,?,'',0,?,?) ON CONFLICT(member_id) DO NOTHING", id, req.Username, req.Mode, req.ContainerID)
		if err != nil {
			return err
		}
		var owner, mode, target string
		var deleted bool
		if err = tx.QueryRow("SELECT username,deleted,mode,container_id FROM member_container_slots WHERE member_id=?", id).Scan(&owner, &deleted, &mode, &target); err != nil {
			return err
		}
		if owner != req.Username {
			return fmt.Errorf("使用者身份不匹配")
		}
		if deleted {
			return fmt.Errorf("该使用者已删除，不能重新分配资源")
		}
		if mode != req.Mode || mode == "adopt" && target != req.ContainerID {
			return fmt.Errorf("已有分配计划，不能更改领养或新建选择")
		}

		return nil
	})
}

func (plan memberPlan) recover(ctx context.Context, h *Handler, id, owner, actor string) (Record, error) {
	if plan.Endpoint != "" {
		daemon, e := h.daemon(ctx, plan.Endpoint)
		if e != nil {
			return Record{}, e
		}
		if daemon != plan.Daemon {
			return Record{}, fmt.Errorf("Docker daemon 身份改变，不能重试或回收")
		}
	}
	records, err := h.records()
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
		ids, e := h.run(ctx, plan.Endpoint, []string{"ps", "-aq", "--no-trunc"}, "")
		if e != nil {
			return Record{}, e
		}
		for _, cid := range strings.Fields(ids) {
			c, e := h.inspect(ctx, plan.Endpoint, cid)
			if e != nil {
				return Record{}, e
			}
			if strings.TrimPrefix(c.Name, "/") != plan.Request.Name {
				continue
			}
			if err := checkMemberContainer(c, plan, id); err != nil {
				return Record{}, err
			}
			record = Record{ID: c.ID, Endpoint: plan.Endpoint, Daemon: plan.Daemon, Name: plan.Request.Name, Owner: owner, Spec: Spec{plan.Request.Image, plan.Request.Network, plan.Request.Port, plan.Request.GPUs, plan.Request.LocalProxy, plan.BaseDir}, Fingerprint: fingerprint(c), Origin: "create", Gate: plan.Gate}
			return record, h.save(record, actor)
		}
	}
	return record, nil
}

func (req memberRequest) create(ctx context.Context, h *Handler, cfg Config, plan memberPlan, id, actor string) (int, any, error) {
	record, err := plan.recover(ctx, h, id, req.Username, actor)
	if err != nil {
		return containerConflict(err)
	}
	if record.ID == "" {
		next := CreateRequest{Name: "alpha-" + id, Owner: req.Username}
		if plan.Endpoint != "" {
			next = plan.Request
			cfg.Endpoint = plan.Endpoint
			cfg.BaseDir = plan.BaseDir
		}
		next.MemberID = id
		next.SSHKey = req.SSHKey
		next.Password = req.Password
		value, e := h.create(ctx, cfg, next, actor)
		if e != nil {
			return containerConflict(e)
		}
		delete(value, "password")
		value["ssh_host"] = cfg.SSHHost
		return 200, h.containerServiceResult(ctx, value["id"].(string), value), nil
	}
	c, err := h.verify(ctx, record)
	if err != nil {
		return containerConflict(err)
	}
	if err = checkMemberContainer(c, plan, id); err != nil {
		return containerConflict(err)
	}
	if !record.Initialized {
		if !c.State.Running {
			if _, err = h.run(ctx, record.Endpoint, []string{"start", record.ID}, ""); err != nil {
				return containerConflict(err)
			}
		}
		if err = h.installMemberKey(ctx, record, id, req.SSHKey); err != nil {
			return containerConflict(err)
		}
		if err = h.initialize(ctx, record, req.Password, actor); err != nil {
			return containerConflict(err)
		}
	}
	return 200, h.containerServiceResult(ctx, record.ID, map[string]any{"id": record.ID, "name": record.Name, "port": record.Spec.Port, "ssh_host": cfg.SSHHost}), nil
}

// Recovery must not legitimize an unrelated or externally reconfigured container.
func checkMemberContainer(c inspection, p memberPlan, id string) error {
	bad := fmt.Errorf("容器身份或配置与成员创建计划不符，拒绝接管或初始化")
	if c.Config.Labels["project-alpha.member"] != id || c.Config.Labels["project-alpha.owner"] != p.Request.Owner || c.Config.Image != p.Request.Image || c.HostConfig.NetworkMode != p.Request.Network || !strings.Contains(strings.Join(c.Config.Cmd, " "), p.Gate) || len(c.Mounts) != 3 {
		return bad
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

// Clear member-marked keys before releasing ownership. If Docker is unavailable
// or a container is stopped, keep the ownership and report a retryable failure.
func (h *Handler) syncOwnerKeys(ctx context.Context, username, id, keys string) error {
	records, err := h.records()
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Owner != username {
			continue
		}
		c, err := h.verify(ctx, record)
		if err != nil {
			return err
		}
		if !c.State.Running {
			return fmt.Errorf("容器 %s 已停止，请启动后重试公钥同步或删除", record.Name)
		}
		if err = h.installMemberKey(ctx, record, id, keys); err != nil {
			return err
		}
	}
	return nil
}
