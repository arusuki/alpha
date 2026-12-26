package members

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

// AllNodes includes future workers. An empty explicit list grants no nodes.
type NodePermissions struct {
	AllNodes bool     `json:"all_nodes"`
	NodeIDs  []string `json:"node_ids"`
}

func (p NodePermissions) Allows(nodeID string) bool {
	return p.AllNodes || slices.Contains(p.NodeIDs, nodeID)
}

func (p NodePermissions) Validate() error {
	if p.NodeIDs == nil || len(p.NodeIDs) > 128 || p.AllNodes && len(p.NodeIDs) != 0 {
		return httpapi.NewError(400, "请选择全部节点或指定节点；node_ids 必须是数组，最多 128 项")
	}
	seen := map[string]bool{}
	for _, id := range p.NodeIDs {
		if !invitationID.MatchString(id) || seen[id] {
			return httpapi.NewError(400, "授权节点标识无效或重复")
		}
		seen[id] = true
	}
	return nil
}

func (s *Store) workerNames(tx *sql.Tx) (map[string]string, error) {
	if s.Workers == nil {
		return nil, fmt.Errorf("节点目录不可用，无法验证节点权限")
	}
	return s.Workers(tx)
}

func (s *Store) validateNodes(tx *sql.Tx, p NodePermissions) error {
	if err := p.Validate(); err != nil || len(p.NodeIDs) == 0 {
		return err
	}
	workers, err := s.workerNames(tx)
	if err != nil {
		return err
	}
	for _, id := range p.NodeIDs {
		if _, found := workers[id]; !found {
			return httpapi.NewError(400, "授权节点不存在或不是 worker，请刷新节点列表")
		}
	}
	return nil
}

func (s *Store) NodePermissions(memberID string) (NodePermissions, error) {
	var raw string
	if err := s.SQL.QueryRow("SELECT permissions FROM member_node_permissions WHERE member_id=?", memberID).Scan(&raw); err != nil {
		return NodePermissions{}, fmt.Errorf("使用者节点权限不可用: %w", err)
	}
	return parseNodePermissions(raw)
}

func (s *Store) SetNodePermissions(id, actor string, p NodePermissions) error {
	return s.Transaction(func(tx *sql.Tx) error {
		if err := s.validateNodes(tx, p); err != nil {
			return err
		}
		member, err := Lookup(tx, id)
		if err != nil {
			return err
		}
		if member.Status != "active" {
			return httpapi.NewError(409, "使用者正在删除，不能修改权限")
		}
		raw := httpapi.JSONText(p)
		result, err := tx.Exec("UPDATE member_node_permissions SET permissions=? WHERE member_id=?", raw, id)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return httpapi.NewError(409, "使用者节点权限缺失，请检查数据库升级")
		}
		return platform.Audit(tx, actor, "member.node_permissions", id+" / "+raw)
	})
}

func parseNodePermissions(raw string) (NodePermissions, error) {
	var p NodePermissions
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return p, fmt.Errorf("节点权限格式无效: %w", err)
	}
	return p, p.Validate()
}

func activeInvitation(tx *sql.Tx, code string) (string, string, error) {
	var id, raw string
	err := tx.QueryRow(`SELECT i.id,p.permissions FROM member_invitations i LEFT JOIN invitation_node_permissions p ON p.invitation_id=i.id
 WHERE i.code_hash=? AND i.revoked=0 AND i.used<i.quota`, hashCode(code)).Scan(&id, &raw)
	if err == sql.ErrNoRows {
		return "", "", httpapi.NewError(400, "邀请码无效或已失效")
	}
	return id, raw, err
}

func (s *Store) InvitationPermissions(code string) (NodePermissions, error) {
	if !codePattern.MatchString(code) {
		return NodePermissions{}, httpapi.NewError(400, "邀请码无效或已失效")
	}
	tx, err := s.SQL.Begin()
	if err != nil {
		return NodePermissions{}, err
	}
	defer tx.Rollback()
	_, raw, err := activeInvitation(tx, code)
	if err != nil {
		return NodePermissions{}, err
	}
	return parseNodePermissions(raw)
}
