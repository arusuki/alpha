package containers

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
	"project-alpha/internal/sshkeys"
)

// Adoption binds a full Docker identity and only adds the member key. It never
// recreates, initializes, starts, or changes the password of an existing container.
func (h *memberManager) adoptMember(ctx context.Context, cfg Config, id, username, key, target, expectedOwner, actor string) (int, any, error) {
	fail := func(err error) (int, any, error) { return 0, nil, httpapi.NewError(409, err.Error()) }
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return fail(err)
	}
	var record Record
	for _, v := range records {
		if v.ID == target {
			record = v
		} else if v.Owner == username {
			return fail(fmt.Errorf("该使用者在此 node 已有容器 %s", v.Name))
		}
	}
	if record.ID == "" {
		return fail(fmt.Errorf("容器未接管，请先通过 CLI 导入"))
	}
	// Unimported containers also count toward the per-node limit.
	refs, err := h.docker.run(ctx, cfg.Endpoint, []string{"ps", "-aq", "--no-trunc"}, "")
	if err != nil {
		return fail(err)
	}
	for _, ref := range strings.Fields(refs) {
		if ref == target {
			continue
		}
		c, e := h.docker.inspect(ctx, cfg.Endpoint, ref)
		if e != nil {
			return fail(e)
		}
		owner, e := h.db.ContainerOwner(c.ID, inspectionOwner(c))
		if e != nil {
			return fail(e)
		}
		if owner == username {
			return fail(fmt.Errorf("该使用者在此 node 已有容器 %s", strings.TrimPrefix(c.Name, "/")))
		}
	}
	if record.Owner != expectedOwner {
		return fail(fmt.Errorf("容器归属已变化，请刷新后重试"))
	}
	if !record.Initialized {
		return fail(fmt.Errorf("容器尚未完成初始化，不能领养"))
	}
	c, err := h.docker.verify(ctx, record)
	if err != nil {
		return fail(err)
	}
	if !c.State.Running || c.State.Paused || c.State.Restarting || c.State.Dead {
		return fail(fmt.Errorf("请先启动或修复已有容器后重试领养"))
	}
	// Claim ownership before writing SSH keys. The durable slot makes retries
	// idempotent and prevents another member from adopting during key installation.
	err = h.db.Transaction(func(tx *sql.Tx) error {
		owner, err := platform.ManagedOwner(tx, record)
		if err != nil {
			return err
		}
		if owner != expectedOwner {
			return fmt.Errorf("容器归属已变化，请刷新后重试")
		}
		if err := platform.SetContainerOwner(tx, target, username); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "member.container.adopt", id+" / "+target)
	})
	if err != nil {
		return fail(err)
	}
	if err := h.lifecycle.installMemberKey(ctx, record, id, key); err != nil {
		return fail(err)
	}
	return 200, h.services.containerServiceResult(ctx, record.ID, map[string]any{"id": record.ID, "name": record.Name, "port": record.Spec.Port, "ssh_host": cfg.SSHHost}), nil
}

func (h *memberManager) reselect(w http.ResponseWriter, r *http.Request, u platform.User, id string) (int, any, error) {
	if r.Method != "POST" || !sshkeys.ID.MatchString(id) {
		return 0, nil, httpapi.NewError(400, "重选请求无效")
	}
	var req platform.AdoptionChange
	if err := httpapi.DecodeBody(w, r, &req); err != nil {
		return 0, nil, err
	}
	if !validOwner(req.Username) || !fullID.MatchString(req.Previous) || req.Target == req.Previous || !validAssignment(req.Mode, req.Target) {
		return 0, nil, httpapi.NewError(400, "领养重选参数无效")
	}
	op := &operation{node: true}
	if !h.ops.try(op) {
		return 0, nil, httpapi.NewError(http.StatusLocked, errBusy.Error())
	}
	defer h.ops.done(op)
	if err := h.replaceAdoption(r.Context(), id, u.Username, req); err != nil {
		return containerConflict(err)
	}
	return 200, map[string]string{"previous_target_id": req.Previous, "mode": req.Mode, "container_id": req.Target}, nil
}

func (h *memberManager) replaceAdoption(ctx context.Context, id, actor string, req platform.AdoptionChange) error {
	cfg, err := loadConfig(h.db)
	if err != nil {
		return err
	}
	if err = h.confirmMissing(ctx, cfg.Endpoint, req.Previous); err != nil {
		return err
	}
	return h.db.Transaction(func(tx *sql.Tx) error {
		var current Config
		if err := platform.ContainerSettingsTx(tx, &current); err != nil {
			return err
		}
		if current.Endpoint != cfg.Endpoint {
			return fmt.Errorf("Docker endpoint 已变化，请重试")
		}
		return platform.ReplaceAdoption(tx, id, actor, req)
	})
}

func (h *memberManager) confirmMissing(ctx context.Context, endpoint, target string) error {
	daemon, err := h.docker.daemon(ctx, endpoint)
	if err != nil {
		return err
	}
	ids, err := h.docker.importRefs(ctx, endpoint, nil)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id == target {
			return fmt.Errorf("原领养容器仍存在，请按原选择重试；已解除接管的容器请先重新导入")
		}
	}
	current, err := h.docker.daemon(ctx, endpoint)
	if err != nil {
		return err
	}
	if current != daemon {
		return fmt.Errorf("Docker daemon 身份变化，拒绝重选")
	}
	return nil
}
