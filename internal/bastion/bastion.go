// Package bastion manages shared access through remote share nodes.
package bastion

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
	"project-alpha/internal/tailscale"
)

//go:embed schema.sql
var schema string

func Initialize(tx *sql.Tx) error {
	if err := tailscale.Initialize(tx); err != nil {
		return err
	}
	_, err := tx.Exec(schema)
	return err
}

type Network interface {
	platform.Module
	Devices(context.Context) ([]tailscale.Device, int64, error)
	Invites(context.Context, string) ([]tailscale.Invite, error)
	CreateInvite(context.Context, string) (tailscale.Invite, error)
	DeleteInvite(context.Context, string) error
}

type memberDirectory interface {
	AccessMembers(*sql.Tx, []string) ([]members.Member, error)
	ReplaceSSHKeys(*sql.Tx, string, string) (string, string, error)
}

type accessPool struct {
	directory     memberDirectory
	RemoteCommand func(context.Context, ShareNode, CommandRequest) (CommandReply, error)
	DB            *platform.Database
	Tailscale     Network
	accessJobs    accessQueue
	removing      sync.Map // share ID -> keys being removed by its sole queue consumer
}

type Handler struct {
	accessPool
	mu           sync.Mutex
	sshConfig    atomic.Pointer[sshSettings]
	sshConfigErr error
}

func NewHandler(db *platform.Database, directory memberDirectory) *Handler {
	h := &Handler{accessPool: accessPool{DB: db, directory: directory, Tailscale: tailscale.NewHandler(db, requireEmptyPool)}}
	cfg, err := h.sshSettings()
	h.sshConfigErr = err
	if err == nil {
		h.sshConfig.Store(&cfg)
	}
	h.RemoteCommand = h.sshCommand
	return h
}

func IsRoute(path string) bool {
	return strings.HasPrefix(path, "/api/bastion/") || tailscale.IsRoute(path)
}

func (h *accessPool) Reserve(tx *sql.Tx, m members.Member) error {
	if err := queueKeySync(tx, m.ID); err != nil {
		return err
	}
	return h.allocate(tx, m.ID)
}

func (h *accessPool) allocate(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`UPDATE member_access SET tailscale_id=COALESCE(tailscale_id,(SELECT b.id FROM bastion_tailscale b LEFT JOIN member_access a ON a.tailscale_id=b.id WHERE b.enabled=1 GROUP BY b.id ORDER BY count(a.member_id),b.id LIMIT 1)) WHERE member_id=?`, id)
	if err != nil {
		return err
	}
	return h.checkKeyRemoval(tx, id)
}

type Access struct {
	MemberID     string `json:"member_id"`
	Username     string `json:"username"`
	TailscaleID  string `json:"tailscale_id"`
	InviteID     string `json:"invite_id"`
	InviteURL    string `json:"invite_url"`
	InviteState  string `json:"invite_state"`
	AcceptedBy   string `json:"accepted_by"`
	KeyState     string `json:"key_state"`
	Error        string `json:"error"`
	ShareHost    string `json:"share_host"`
	ShareSSHPort int    `json:"share_ssh_port"`
	StatusPort   int    `json:"status_port"`
}

func (h *accessPool) Access(id string) (Access, error) {
	var a Access
	tx, err := h.DB.SQL.Begin()
	if err != nil {
		return a, err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT a.member_id,COALESCE(a.tailscale_id,''),a.invite_id,a.invite_url,a.invite_state,a.accepted_by,a.key_state,a.error,COALESCE(b.ssh_host,''),COALESCE(b.ssh_port,0),COALESCE(b.status_port,0) FROM member_access a LEFT JOIN bastion_tailscale b ON b.id=a.tailscale_id WHERE a.member_id=?`, id).Scan(&a.MemberID, &a.TailscaleID, &a.InviteID, &a.InviteURL, &a.InviteState, &a.AcceptedBy, &a.KeyState, &a.Error, &a.ShareHost, &a.ShareSSHPort, &a.StatusPort)
	if err != nil {
		return a, err
	}
	m, err := h.accessMember(tx, id)
	a.Username = m.Username
	return a, err
}

func (h *Handler) Apply(ctx context.Context, id string, remove bool) error {
	action := revokeAccess
	if !remove {
		action = publishAccess
		if err := h.DB.Transaction(func(tx *sql.Tx) error { return h.allocate(tx, id) }); err != nil {
			return err
		}
	}
	return h.accessJobs.submit(h, accessTask{ctx: ctx, id: id, action: action})
}

func (h *Handler) applyAccess(ctx context.Context, a Access, remove bool) error {
	id := a.MemberID
	var err error
	var problems []string
	if err = applyInvite(ctx, h.DB, h.Tailscale, a, remove); err != nil {
		problems = append(problems, err.Error())
	}
	if a.KeyState != "deleted" && (remove || a.KeyState != "ready") {
		if err = h.syncNodeKeys(ctx, a.TailscaleID, id, remove); err != nil {
			problems = append(problems, err.Error())
		}
	}
	_, err = h.DB.SQL.Exec("UPDATE member_access SET error=?,updated_at=? WHERE member_id=?", strings.Join(problems, "；"), platform.Now(), id)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "；"))
	}
	return nil
}

func (h *Handler) Refresh(ctx context.Context, id, resolve string, absent bool, actor string) error {
	return h.accessJobs.submit(h, accessTask{ctx: ctx, id: id, resolve: resolve, absent: absent, actor: actor, action: reviewInvite})
}

func refreshInvite(ctx context.Context, db *platform.Database, network Network, a Access, resolve string, absent bool, actor string) error {
	id := a.MemberID
	invites, err := network.Invites(ctx, a.TailscaleID)
	if err != nil {
		return err
	}
	var known map[string]bool
	if absent || resolve != "" {
		if absent && resolve != "" || a.InviteState != "unknown" && a.InviteState != "creating" {
			return httpapi.NewError(409, "仅可核对结果未知的邀请")
		}
		known, err = previousInvites(db.SQL, id)
		if err != nil {
			return err
		}
	}
	if absent {
		for _, v := range invites {
			if !known[v.ID] {
				return httpapi.NewError(409, "节点仍有新增邀请，请关联或在 Tailscale 控制台先核对并撤销")
			}
		}
		return db.Transaction(func(tx *sql.Tx) error {
			if e := recordInvite(tx, id, "pending", tailscale.Invite{}, ""); e != nil {
				return e
			}
			return platform.Audit(tx, actor, "bastion.invite.absent", id)
		})
	}
	target := a.InviteID
	if resolve != "" {
		if known[resolve] {
			return httpapi.NewError(409, "该邀请在本次分配前已存在")
		}
		target = resolve
	}
	for _, v := range invites {
		if v.ID != target {
			continue
		}
		if !tailscale.ValidInvite(v) {
			return httpapi.NewError(409, "邀请必须是有效的单次分享")
		}
		state := "invited"
		if v.Accepted {
			state = "accepted"
		}
		return db.Transaction(func(tx *sql.Tx) error {
			e := recordInvite(tx, id, state, v, "")
			if platform.IsConstraint(e) {
				return httpapi.NewError(409, "该邀请已关联其他使用者")
			}
			if e != nil {
				return e
			}
			return platform.Audit(tx, actor, "bastion.invite.sync", id)
		})
	}
	return httpapi.NewError(409, "未找到对应邀请；请在 Tailscale 控制台核对，不自动重新分享")
}

func (h *Handler) Dispatch(w http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
	if u.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
	}
	if strings.HasPrefix(r.URL.Path, "/api/bastion/ssh") {
		return h.dispatchSSH(w, r, u)
	}
	if strings.HasPrefix(r.URL.Path, "/api/bastion/keys/") {
		return h.dispatchKeys(w, r, u.Username)
	}
	if tailscale.IsRoute(r.URL.Path) {
		return h.Tailscale.Dispatch(w, r, u)
	}
	if r.Method == "GET" && r.URL.Path == "/api/bastion/resources" {
		return h.resources(r.Context())
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/bastion/"), "/")
	if len(parts) == 3 && parts[0] == "members" && (parts[2] == "refresh" || parts[2] == "resolve-invite") && r.Method == "POST" {
		var req struct {
			InviteID      string `json:"invite_id"`
			ConfirmAbsent bool   `json:"confirm_absent"`
		}
		if e := httpapi.DecodeBody(w, r, &req); e != nil {
			return 0, nil, e
		}
		if parts[2] == "resolve-invite" && req.InviteID == "" && !req.ConfirmAbsent {
			return 0, nil, httpapi.NewError(400, "需指定邀请 ID")
		}
		e := h.Refresh(r.Context(), parts[1], req.InviteID, req.ConfirmAbsent, u.Username)
		return 200, map[string]bool{"ok": e == nil}, e
	}
	if len(parts) == 3 && parts[0] == "tailscale" && parts[2] == "invites" && r.Method == "GET" {
		v, e := h.Tailscale.Invites(r.Context(), parts[1])
		return 200, map[string]any{"invites": v}, e
	}
	if len(parts) == 2 && parts[0] == "tailscale" {
		if r.Method == "DELETE" {
			h.mu.Lock()
			defer h.mu.Unlock()
			err := h.removeShare(parts[1], u.Username)
			return 200, map[string]bool{"ok": err == nil}, err
		}
		if r.Method == "PUT" {
			var req shareUpdate
			if err := httpapi.DecodeBody(w, r, &req); err != nil {
				return 0, nil, err
			}
			err := h.updateShare(r.Context(), parts[1], req, u.Username)
			return 200, map[string]bool{"ok": err == nil}, err
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (h *accessPool) accessMember(tx *sql.Tx, id string) (members.Member, error) {
	list, err := h.directory.AccessMembers(tx, []string{id})
	if err != nil {
		return members.Member{}, err
	}
	if len(list) != 1 {
		return members.Member{}, sql.ErrNoRows
	}
	return list[0], nil
}

func (h *accessPool) assignments() ([]map[string]any, error) {
	tx, err := h.DB.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := platform.Rows(tx, "SELECT * FROM member_access")
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	byID := make(map[string]map[string]any, len(rows))
	for _, row := range rows {
		id := row["member_id"].(string)
		ids = append(ids, id)
		byID[id] = row
		delete(row, "invite_before")
	}
	list, err := h.directory.AccessMembers(tx, ids)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt > list[j].CreatedAt })
	for i, m := range list {
		entry := byID[m.ID]
		entry["username"], entry["member_status"] = m.Username, m.Status
		rows[i] = entry
	}
	return rows, nil
}

func (h *accessPool) resources(ctx context.Context) (int, any, error) {
	t, e := platform.Rows(h.DB.SQL, "SELECT b.*,count(a.member_id) AS member_count FROM bastion_tailscale b LEFT JOIN member_access a ON a.tailscale_id=b.id GROUP BY b.id ORDER BY b.name")
	if e != nil {
		return 0, nil, e
	}
	assignments, e := h.assignments()
	if e != nil {
		return 0, nil, e
	}
	keys, problem, poolErr := h.keyPool(ctx)
	if poolErr != nil {
		return 0, nil, poolErr
	}
	return 200, map[string]any{"tailscale": t, "assignments": assignments, "key_pool": map[string]any{"keys": keys, "error": problem}}, nil
}

func (h *Handler) dispatchKeys(w http.ResponseWriter, r *http.Request, actor string) (int, any, error) {
	if r.Method == "POST" && r.URL.Path == "/api/bastion/keys/sync" {
		if err := httpapi.DecodeBody(w, r, &struct{}{}); err != nil {
			return 0, nil, err
		}
		err := h.SyncKeys(r.Context())
		if err == nil {
			err = platform.Audit(h.DB.SQL, actor, "bastion.key.sync", JumpUser)
		}
		return 200, map[string]bool{"ok": err == nil}, err
	}
	if r.Method == "DELETE" {
		if err := httpapi.DecodeBody(w, r, &struct{}{}); err != nil {
			return 0, nil, err
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/bastion/keys/"), "/")
		if len(parts) != 2 {
			return 0, nil, httpapi.NewError(400, "需指定 share node 和公钥条目")
		}
		err := h.cleanFreeKey(r.Context(), parts[0], parts[1], actor)
		return 200, map[string]bool{"ok": err == nil}, err
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}
