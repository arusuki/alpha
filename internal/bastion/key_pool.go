package bastion

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
	"project-alpha/internal/sshkeys"
)

type poolMember struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Status    string `json:"status"`
	PublicKey string `json:"-"`
}
type poolKey struct {
	ID          string       `json:"id"`
	NodeID      string       `json:"node_id"`
	NodeName    string       `json:"node_name"`
	PublicKey   string       `json:"public_key"`
	Fingerprint string       `json:"fingerprint"`
	State       string       `json:"state"`
	Members     []poolMember `json:"members"`
}

func poolMembers(q platform.Queryer, node string) ([]poolMember, error) {
	rows, err := q.Query(`SELECT m.id,m.username,m.ssh_public_key,m.status FROM members m JOIN member_access a ON a.member_id=m.id WHERE a.tailscale_id=? AND (m.status='active' OR a.key_state<>'deleted') ORDER BY m.username,m.id`, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []poolMember{}
	for rows.Next() {
		var m poolMember
		if err = rows.Scan(&m.ID, &m.Username, &m.PublicKey, &m.Status); err != nil {
			return nil, err
		}
		m.PublicKey, err = sshkeys.NormalizeList(m.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("使用者 %s 的公钥无效: %w", m.Username, err)
		}
		for _, key := range strings.Split(m.PublicKey, "\n") {
			entry := m
			entry.PublicKey = key
			out = append(out, entry)
		}
	}
	return out, rows.Err()
}

func keyReferenced(members []poolMember, key string) bool {
	for _, m := range members {
		if m.PublicKey == key {
			return true
		}
	}
	return false
}

func indexPool(s ShareNode, v keySnapshot, members []poolMember) []poolKey {
	index := map[string][]poolMember{}
	for _, member := range members {
		index[member.PublicKey] = append(index[member.PublicKey], member)
	}
	out := make([]poolKey, 0, len(v.Keys))
	for id, key := range v.Keys {
		blob, _ := base64.StdEncoding.DecodeString(strings.Fields(key)[1])
		digest := sha256.Sum256(blob)
		refs := index[key]
		if refs == nil {
			refs = []poolMember{}
		}
		state := "free"
		if len(refs) > 0 {
			state = "used"
		}
		out = append(out, poolKey{id, s.ID, s.Name, key, "SHA256:" + base64.RawStdEncoding.EncodeToString(digest[:]), state, refs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func ensurePoolKeys(v *keySnapshot, keys ...string) {
	present := map[string]bool{}
	for _, key := range v.Keys {
		present[key] = true
	}
	for _, key := range keys {
		if present[key] {
			continue
		}
		for {
			id := platform.RandomHex(16)
			if _, ok := v.Keys[id]; !ok {
				v.Keys[id] = key
				present[key] = true
				break
			}
		}
	}
}

func (h *accessPool) keyPool(ctx context.Context) ([]poolKey, string, error) {
	shares, err := h.shares()
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 13*time.Second)
	defer cancel()
	keys := make([][]poolKey, len(shares))
	problems := make([]string, len(shares))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, s := range shares {
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				problems[i] = s.Name + ": SSH 查询超时"
				return
			}
			reply, e := h.RemoteCommand(ctx, s, CommandRequest{Operation: "inspect"})
			if e != nil {
				problems[i] = s.Name + ": " + e.Error()
				return
			}
			members, e := poolMembers(h.DB.SQL, s.ID)
			if e != nil {
				problems[i] = s.Name + ": " + e.Error()
				return
			}
			keys[i] = indexPool(s, keySnapshot{Version: reply.Version, Keys: reply.Keys}, members)
		})
	}
	wg.Wait()
	out := []poolKey{}
	errors := []string{}
	for i := range shares {
		out = append(out, keys[i]...)
		if problems[i] != "" {
			errors = append(errors, problems[i])
		}
	}
	return out, strings.Join(errors, "；"), nil
}

// Check new references in their own write transaction. The node consumer
// publishes its removal set before rechecking references on the same DB.
func (h *accessPool) checkKeyRemoval(tx *sql.Tx, id string) error {
	var node, keys string
	if err := tx.QueryRow("SELECT COALESCE(a.tailscale_id,''),m.ssh_public_key FROM member_access a JOIN members m ON m.id=a.member_id WHERE m.id=?", id).Scan(&node, &keys); err != nil {
		return err
	}
	if removing, ok := h.removing.Load(node); ok {
		for _, k := range strings.Split(keys, "\n") {
			if slices.Contains(removing.([]string), k) {
				return httpapi.NewError(409, "该公钥正在从分享节点移除，请稍后重试")
			}
		}
	}
	return nil
}

func (h *Handler) ChangeMemberKeys(member, value string, queue func(*sql.Tx) error) error {
	value, err := sshkeys.NormalizeList(value)
	if err != nil {
		return httpapi.NewError(400, err.Error())
	}
	return h.DB.Transaction(func(tx *sql.Tx) error {
		var old, status string
		if err := tx.QueryRow("SELECT ssh_public_key,status FROM members WHERE id=?", member).Scan(&old, &status); err != nil {
			return err
		}
		if status != "active" {
			return httpapi.NewError(409, "使用者正在删除，不能修改公钥")
		}
		wanted := map[string]bool{}
		for _, key := range strings.Split(value, "\n") {
			wanted[key] = true
		}
		old, err = sshkeys.NormalizeList(old)
		if err != nil {
			return err
		}
		for _, key := range strings.Split(old, "\n") {
			if !wanted[key] {
				if _, err := tx.Exec("INSERT OR IGNORE INTO member_key_revocations VALUES(?,?)", member, key); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec("UPDATE members SET ssh_public_key=? WHERE id=?", value, member); err != nil {
			return err
		}
		if err := h.checkKeyRemoval(tx, member); err != nil {
			return err
		}
		if err := queueKeySync(tx, member); err != nil {
			return err
		}
		return queue(tx)
	})
}

// Registration and rotation both request publication. Keep an existing
// invitation and never revive a revoked key.
func queueKeySync(tx *sql.Tx, id string) error {
	return accessChanged(tx.Exec(`INSERT INTO member_access(member_id,key_state,updated_at) VALUES(?,'pending',?)
 ON CONFLICT(member_id) DO UPDATE SET key_state='pending',error='',updated_at=excluded.updated_at
 WHERE key_state IN ('pending','ready')`, id, platform.Now()))
}

// The node queue serializes remote writes. Compare the exact inputs again
// before revocation and before acknowledging the result in SQLite.
type keyChange struct {
	node    string
	members []poolMember
	revoked []string
}

func nodeKeys(tx *sql.Tx, node, member string, remove bool) (keyChange, error) {
	c := keyChange{node: node}
	members, err := poolMembers(tx, node)
	if err != nil {
		return c, err
	}
	retained := map[string]bool{}
	for _, m := range members {
		selected := m.ID == member || member == "" && m.Status == "active"
		if selected {
			if !remove && m.Status != "active" {
				return c, httpapi.NewError(409, "使用者正在删除，不能发布公钥")
			}
			c.members = append(c.members, m)
		}
		if !selected || !remove {
			retained[m.PublicKey] = true
		}
	}
	if member != "" && len(c.members) == 0 {
		return c, httpapi.NewError(409, "分享节点分配已变化，请重试")
	}
	rows, err := platform.Rows(tx, `SELECT DISTINCT r.public_key FROM member_key_revocations r
 JOIN members m ON m.id=r.member_id JOIN member_access a ON a.member_id=m.id
 WHERE a.tailscale_id=? AND ((?='' AND m.status='active') OR m.id=?)`, node, member, member)
	if err != nil {
		return c, err
	}
	for _, row := range rows {
		key := row["public_key"].(string)
		if !retained[key] {
			c.revoked = append(c.revoked, key)
		}
	}
	if remove {
		for _, m := range c.members {
			if !retained[m.PublicKey] {
				c.revoked = append(c.revoked, m.PublicKey)
			}
		}
	}
	sort.Strings(c.revoked)
	c.revoked = slices.Compact(c.revoked)
	return c, nil
}

func (c keyChange) check(tx *sql.Tx, member string, remove bool) error {
	current, err := nodeKeys(tx, c.node, member, remove)
	if err != nil {
		return err
	}
	if !slices.Equal(c.members, current.members) || !slices.Equal(c.revoked, current.revoked) {
		return httpapi.NewError(409, "同步期间公钥或成员已变化，请重试")
	}
	return nil
}

func (h *Handler) syncNodeKeys(ctx context.Context, node, member string, remove bool) error {
	if node == "" {
		if !remove {
			return fmt.Errorf("尚未分配 share node，无法发布跳板公钥")
		}
		return h.DB.Transaction(func(tx *sql.Tx) error { return finishKeySync(tx, member, true) })
	}
	var change keyChange
	err := h.DB.Transaction(func(tx *sql.Tx) error {
		var err error
		change, err = nodeKeys(tx, node, member, remove)
		return err
	})
	if err != nil || len(change.members) == 0 {
		return err
	}
	// An assigned share cannot be moved or removed until its last member leaves.
	share, err := h.share(node)
	if err != nil {
		return err
	}
	if !remove {
		keys := make([]string, 0, len(change.members))
		for _, m := range change.members {
			keys = append(keys, m.PublicKey)
		}
		sort.Strings(keys)
		if _, err = h.RemoteCommand(ctx, share, CommandRequest{Operation: "ensure", Keys: slices.Compact(keys)}); err != nil {
			return err
		}
	}
	if len(change.revoked) > 0 {
		h.removing.Store(node, change.revoked)
		defer h.removing.Delete(node)
		if err = h.DB.Transaction(func(tx *sql.Tx) error { return change.check(tx, member, remove) }); err != nil {
			return err
		}
		for _, key := range change.revoked {
			if _, err = h.RemoteCommand(ctx, share, CommandRequest{Operation: "remove", Key: key}); err != nil {
				return err
			}
		}
	}
	return h.DB.Transaction(func(tx *sql.Tx) error {
		if err := change.check(tx, member, remove); err != nil {
			return err
		}
		last := ""
		for _, m := range change.members {
			if m.ID == last {
				continue
			}
			last = m.ID
			if err := finishKeySync(tx, m.ID, remove); err != nil {
				return err
			}
		}
		return nil
	})
}

func finishKeySync(tx *sql.Tx, id string, remove bool) error {
	if _, err := tx.Exec("DELETE FROM member_key_revocations WHERE member_id=?", id); err != nil {
		return err
	}
	if remove {
		return accessChanged(tx.Exec("UPDATE member_access SET key_state='deleted',updated_at=? WHERE member_id=? AND key_state IN ('pending','ready')", platform.Now(), id))
	}
	return accessChanged(tx.Exec("UPDATE member_access SET key_state='ready',updated_at=? WHERE member_id=? AND key_state IN ('pending','ready')", platform.Now(), id))
}

func (h *Handler) SyncKeys(ctx context.Context) error {
	shares, err := h.shares()
	if err != nil {
		return err
	}
	var problems []string
	for _, s := range shares {
		if err := h.accessJobs.submit(h, accessTask{action: ensureNodeKeys, ctx: ctx, node: s.ID}); err != nil {
			problems = append(problems, s.Name+": "+err.Error())
		}
	}
	if len(problems) > 0 {
		return httpapi.NewError(502, strings.Join(problems, "；"))
	}
	return nil
}

func (h *Handler) cleanFreeKey(ctx context.Context, node, entry, actor string) error {
	if !sshkeys.ID.MatchString(entry) {
		return httpapi.NewError(400, "公钥池条目标识无效")
	}
	return h.accessJobs.submit(h, accessTask{action: cleanFreeKey, ctx: ctx, node: node, entry: entry, actor: actor})
}

func (h *accessPool) cleanEntry(ctx context.Context, node, entry, actor string) error {
	s, err := h.share(node)
	if err == sql.ErrNoRows {
		return httpapi.NewError(404, "分享节点不存在")
	}
	if err != nil {
		return err
	}
	reply, err := h.RemoteCommand(ctx, s, CommandRequest{Operation: "inspect"})
	if err != nil {
		return err
	}
	key, ok := reply.Keys[entry]
	if !ok {
		return httpapi.NewError(404, "公钥条目已不存在，请刷新")
	}
	h.removing.Store(node, []string{key})
	defer h.removing.Delete(node)
	current, err := h.share(node)
	if err != nil {
		return err
	}
	if current != s {
		return httpapi.NewError(409, "分享节点已变化，请重新载入")
	}
	members, err := poolMembers(h.DB.SQL, node)
	if err != nil {
		return err
	}
	if keyReferenced(members, key) {
		return httpapi.NewError(409, "该公钥已有使用者关联，不能按 free 清理")
	}
	if _, err = h.RemoteCommand(ctx, s, CommandRequest{Operation: "clean", Entry: entry}); err != nil {
		return err
	}
	return platform.Audit(h.DB.SQL, actor, "bastion.key.clean", node+"/"+entry)
}
