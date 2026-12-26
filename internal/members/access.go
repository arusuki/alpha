package members

import (
	"database/sql"
	"fmt"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/sshkeys"
)

// AccessMembers projects only fields needed by sharing, in the same snapshot
// as the selected member_access rows.
func (s *Store) AccessMembers(tx *sql.Tx, ids []string) ([]Member, error) {
	if len(ids) == 0 {
		return []Member{}, nil
	}
	rows, err := tx.Query(`SELECT id,username,ssh_public_key,status,created_at FROM members
 WHERE id IN (SELECT value FROM json_each(?)) ORDER BY username,id`, httpapi.JSONText(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Member, 0, len(ids))
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.ID, &m.Username, &m.SSHKey, &m.Status, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) != len(ids) {
		return nil, fmt.Errorf("分享节点的使用者记录缺失或重复，请检查数据库")
	}
	return out, nil
}

func (s *Store) ReplaceSSHKeys(tx *sql.Tx, id, raw string) (string, string, error) {
	keys, err := sshkeys.NormalizeList(raw)
	if err != nil {
		return "", "", httpapi.NewError(400, err.Error())
	}
	m, err := Lookup(tx, id)
	if err != nil {
		return "", "", err
	}
	if m.Status != "active" {
		return "", "", httpapi.NewError(409, "使用者正在删除，不能修改公钥")
	}
	old, err := sshkeys.NormalizeList(m.SSHKey)
	if err != nil {
		return "", "", err
	}
	result, err := tx.Exec("UPDATE members SET ssh_public_key=? WHERE id=? AND status='active'", keys, id)
	if err != nil {
		return "", "", err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", "", err
	}
	if count != 1 {
		return "", "", httpapi.NewError(409, "使用者公钥未更新，请刷新后重试")
	}
	return old, keys, nil
}
