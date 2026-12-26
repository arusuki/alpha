package bastion

import (
	"context"
	"database/sql"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
	"project-alpha/internal/tailscale"
)

type ShareNode struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Enabled    bool   `json:"enabled"`
	SSHHost    string `json:"ssh_host"`
	SSHPort    int    `json:"ssh_port"`
	StatusPort int    `json:"status_port"`
	ControlURL string `json:"control_url"`
}
type shareUpdate struct {
	Enabled *bool   `json:"enabled"`
	SSHHost *string `json:"ssh_host"`
	SSHPort *int    `json:"ssh_port"`
}

func (s ShareNode) validateSSH() error {
	host, err := platform.InternalIP(s.SSHHost)
	if err != nil {
		return err
	}
	if host != s.SSHHost || s.SSHPort < 1 || s.SSHPort > 65535 {
		return httpapi.NewError(400, "分享节点需使用有效 IP 和 SSH 端口")
	}
	return nil
}

func (s ShareNode) validate() error {
	if err := s.validateSSH(); err != nil {
		return err
	}
	if s.StatusPort < 1024 || s.StatusPort > 65535 || s.SSHPort == s.StatusPort {
		return httpapi.NewError(400, "分享节点需使用有效 IP、SSH 端口及不同的 1024–65535 入口端口")
	}
	return nil
}

func ShareEntrance(db *sql.DB, host, port string) (bool, error) {
	var shared bool
	err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM bastion_tailscale WHERE ssh_host=? AND CAST(status_port AS TEXT)=?)", host, port).Scan(&shared)
	return shared, err
}

const selectShares = "SELECT id,name,enabled,ssh_host,ssh_port,status_port,control_url FROM bastion_tailscale"

func (s *ShareNode) columns() []any {
	return []any{&s.ID, &s.Name, &s.Enabled, &s.SSHHost, &s.SSHPort, &s.StatusPort, &s.ControlURL}
}

func (h *accessPool) share(id string) (ShareNode, error) {
	var s ShareNode
	err := h.DB.SQL.QueryRow(selectShares+" WHERE id=?", id).Scan(s.columns()...)
	return s, err
}

func (h *accessPool) shares() ([]ShareNode, error) {
	rows, err := h.DB.SQL.Query(selectShares + " ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ShareNode{}
	for rows.Next() {
		var s ShareNode
		if err = rows.Scan(s.columns()...); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func requireEmptyPool(tx *sql.Tx) error {
	var inUse bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bastion_tailscale)").Scan(&inUse); err != nil {
		return err
	}
	if inUse {
		return httpapi.NewError(409, "请先清理分享和节点池，再切换 Tailnet 或清除凭据")
	}
	return nil
}

func (h *accessPool) requireUnassigned(tx *sql.Tx, id string) error {
	if _, busy := h.removing.Load(id); busy {
		return httpapi.NewError(409, "节点正在移除公钥，请稍后重试")
	}
	var member string
	err := tx.QueryRow("SELECT member_id FROM member_access WHERE tailscale_id=? LIMIT 1", id).Scan(&member)
	switch err {
	case sql.ErrNoRows:
		return nil
	case nil:
		return httpapi.NewError(409, "分享节点仍有关联使用者，请先回收分配")
	default:
		return err
	}
}

func (h *accessPool) removeShare(id, actor string) error {
	return h.DB.Transaction(func(tx *sql.Tx) error {
		if err := h.requireUnassigned(tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM bastion_tailscale WHERE id=?", id); err != nil {
			return err
		}
		return platform.Audit(tx, actor, "bastion.resource.remove", id)
	})
}

func (candidate *ShareNode) selectDevice(devices []tailscale.Device) error {
	for _, d := range devices {
		if d.NodeID != candidate.ID || d.IsExternal || !d.Authorized {
			continue
		}
		for _, address := range d.Addresses {
			ip, err := platform.InternalIP(address)
			if err != nil || candidate.SSHHost != "" && candidate.SSHHost != ip {
				continue
			}
			candidate.Name = d.Hostname
			if candidate.Name == "" {
				candidate.Name = d.Name
			}
			candidate.SSHHost = ip
			return nil
		}
	}
	return httpapi.NewError(400, "请选择当前网络已授权的自有节点及其 Tailscale IP")
}

func (h *Handler) updateShare(ctx context.Context, id string, req shareUpdate, actor string) error {
	if req.Enabled == nil {
		return httpapi.NewError(400, "需提供 enabled")
	}
	saved, e := h.share(id)
	exists := e == nil
	if e != nil && e != sql.ErrNoRows {
		return e
	}
	candidate := saved
	if !exists {
		candidate = ShareNode{ID: id, SSHPort: 22}
	}
	candidate.Enabled = *req.Enabled
	if req.SSHHost != nil {
		candidate.SSHHost = *req.SSHHost
	}
	if req.SSHPort != nil {
		candidate.SSHPort = *req.SSHPort
	}
	if !candidate.Enabled && !exists {
		return httpapi.NewError(404, "节点池资源不存在")
	}
	checkNode := candidate.Enabled || req.SSHHost != nil || req.SSHPort != nil
	identity := h.sshConfig.Load()
	var revision int64
	if checkNode {
		devices, rev, err := h.Tailscale.Devices(ctx)
		if err != nil {
			return err
		}
		if err := candidate.selectDevice(devices); err != nil {
			return err
		}
		revision = rev
	}
	if e := candidate.validateSSH(); e != nil {
		return e
	}
	if checkNode {
		reply, e := h.RemoteCommand(ctx, candidate, CommandRequest{Operation: "inspect", DiscoverConfig: true})
		if e != nil {
			return e
		}
		candidate.StatusPort = reply.StatusPort
		candidate.ControlURL = reply.ControlURL
		if e := checkReply(candidate, reply); e != nil {
			return e
		}
	}
	if e := candidate.validate(); e != nil {
		return e
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	current, err := h.share(id)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if current != saved || checkNode && identity != h.sshConfig.Load() {
		return httpapi.NewError(409, "验证期间分享节点或 SSH 配置已修改，请重新载入")
	}
	return h.DB.Transaction(func(tx *sql.Tx) error {
		if checkNode {
			if err := tailscale.CheckRevision(tx, revision); err != nil {
				return err
			}
		}
		if exists && (saved.SSHHost != candidate.SSHHost || saved.SSHPort != candidate.SSHPort || saved.StatusPort != candidate.StatusPort) {
			if err := h.requireUnassigned(tx, candidate.ID); err != nil {
				return err
			}
		}
		_, e := tx.Exec("INSERT INTO bastion_tailscale(id,name,enabled,ssh_host,ssh_port,status_port,control_url) VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,enabled=excluded.enabled,ssh_host=excluded.ssh_host,ssh_port=excluded.ssh_port,status_port=excluded.status_port,control_url=excluded.control_url", candidate.ID, candidate.Name, candidate.Enabled, candidate.SSHHost, candidate.SSHPort, candidate.StatusPort, candidate.ControlURL)
		if e != nil {
			if platform.IsConstraint(e) {
				return httpapi.NewError(409, "分享节点的入口地址和端口已在池中使用")
			}
			return e
		}
		return platform.Audit(tx, actor, "bastion.resource.update", candidate.ID)
	})
}
