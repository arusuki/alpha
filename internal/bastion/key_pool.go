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
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
	"project-alpha/internal/sshkeys"
)

type keyPool struct {
	db        *platform.Database
	directory memberDirectory
	removing  sync.Map // share ID -> keys being removed by its sole queue consumer
}

func (h *keyPool) isRemoving(node string) bool {
	_, busy := h.removing.Load(node)
	return busy
}

func (h *keyPool) accessMember(tx *sql.Tx, id string) (members.Member, error) {
	list, err := h.directory.AccessMembers(tx, []string{id})
	if err != nil {
		return members.Member{}, err
	}
	if len(list) != 1 {
		return members.Member{}, sql.ErrNoRows
	}
	return list[0], nil
}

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

func (h *keyPool) poolMembers(node string) ([]poolMember, error) {
	tx, err := h.db.SQL.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return h.assignedKeys(tx, node)
}

func (h *keyPool) assignedKeys(tx *sql.Tx, node string) ([]poolMember, error) {
	rows, err := platform.Rows(tx.Query("SELECT member_id,key_state FROM member_access WHERE tailscale_id=?", node))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	deleted := make(map[string]bool, len(rows))
	for _, row := range rows {
		id := row["member_id"].(string)
		ids = append(ids, id)
		deleted[id] = row["key_state"] == "deleted"
	}
	list, err := h.directory.AccessMembers(tx, ids)
	if err != nil {
		return nil, err
	}
	out := []poolMember{}
	for _, m := range list {
		if m.Status != "active" && deleted[m.ID] {
			continue
		}
		keys, err := sshkeys.NormalizeList(m.SSHKey)
		if err != nil {
			return nil, fmt.Errorf("使用者 %s 的公钥无效: %w", m.Username, err)
		}
		for _, key := range strings.Split(keys, "\n") {
			out = append(out, poolMember{ID: m.ID, Username: m.Username, Status: m.Status, PublicKey: key})
		}
	}
	return out, nil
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

func (h *keyPool) inspectAll(ctx context.Context, remote remoteCommand) ([]poolKey, string, error) {
	shares, err := listShares(h.db.SQL)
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
			reply, e := remote(ctx, s, CommandRequest{Operation: "inspect"})
			if e != nil {
				problems[i] = s.Name + ": " + e.Error()
				return
			}
			members, e := h.poolMembers(s.ID)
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
func (h *keyPool) checkKeyRemoval(tx *sql.Tx, id string) error {
	var node string
	if err := tx.QueryRow("SELECT COALESCE(tailscale_id,'') FROM member_access WHERE member_id=?", id).Scan(&node); err != nil {
		return err
	}
	if removing, ok := h.removing.Load(node); ok {
		m, err := h.accessMember(tx, id)
		if err != nil {
			return err
		}
		for _, k := range strings.Split(m.SSHKey, "\n") {
			if slices.Contains(removing.([]string), k) {
				return httpapi.NewError(409, "该公钥正在从分享节点移除，请稍后重试")
			}
		}
	}
	return nil
}

func (h *Handler) ChangeMemberKeys(member, value string, queue func(*sql.Tx) error) error {
	return h.DB.Transaction(func(tx *sql.Tx) error {
		old, keys, err := h.keys.directory.ReplaceSSHKeys(tx, member, value)
		if err != nil {
			return err
		}
		wanted := map[string]bool{}
		for _, key := range strings.Split(keys, "\n") {
			wanted[key] = true
		}
		for _, key := range strings.Split(old, "\n") {
			if !wanted[key] {
				if _, err := tx.Exec("INSERT OR IGNORE INTO member_key_revocations VALUES(?,?)", member, key); err != nil {
					return err
				}
			}
		}
		if err := h.keys.checkKeyRemoval(tx, member); err != nil {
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

func (h *keyPool) nodeKeys(tx *sql.Tx, node, member string, remove bool) (keyChange, error) {
	c := keyChange{node: node}
	members, err := h.assignedKeys(tx, node)
	if err != nil {
		return c, err
	}
	retained := map[string]bool{}
	selectedIDs := map[string]bool{}
	for _, m := range members {
		selected := m.ID == member || member == "" && m.Status == "active"
		if selected {
			if !remove && m.Status != "active" {
				return c, httpapi.NewError(409, "使用者正在删除，不能发布公钥")
			}
			c.members = append(c.members, m)
			selectedIDs[m.ID] = true
		}
		if !selected || !remove {
			retained[m.PublicKey] = true
		}
	}
	if member != "" && len(c.members) == 0 {
		return c, httpapi.NewError(409, "分享节点分配已变化，请重试")
	}
	rows, err := platform.Rows(tx.Query(`SELECT r.member_id,r.public_key FROM member_key_revocations r
 JOIN member_access a ON a.member_id=r.member_id WHERE a.tailscale_id=?`, node))
	if err != nil {
		return c, err
	}
	for _, row := range rows {
		key := row["public_key"].(string)
		if selectedIDs[row["member_id"].(string)] && !retained[key] {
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

func (h *keyPool) checkKeys(tx *sql.Tx, c keyChange, member string, remove bool) error {
	current, err := h.nodeKeys(tx, c.node, member, remove)
	if err != nil {
		return err
	}
	if !slices.Equal(c.members, current.members) || !slices.Equal(c.revoked, current.revoked) {
		return httpapi.NewError(409, "同步期间公钥或成员已变化，请重试")
	}
	return nil
}

func (h *keyPool) syncNode(ctx context.Context, remote remoteCommand, node, member string, remove bool) error {
	if node == "" {
		if !remove {
			return fmt.Errorf("尚未分配 share node，无法发布跳板公钥")
		}
		return h.db.Transaction(func(tx *sql.Tx) error { return finishKeySync(tx, member, true) })
	}
	var change keyChange
	err := h.db.Transaction(func(tx *sql.Tx) error {
		var err error
		change, err = h.nodeKeys(tx, node, member, remove)
		return err
	})
	if err != nil || len(change.members) == 0 {
		return err
	}
	// An assigned share cannot be moved or removed until its last member leaves.
	share, err := loadShare(h.db.SQL, node)
	if err != nil {
		return err
	}
	if !remove {
		keys := make([]string, 0, len(change.members))
		for _, m := range change.members {
			keys = append(keys, m.PublicKey)
		}
		sort.Strings(keys)
		if _, err = remote(ctx, share, CommandRequest{Operation: "ensure", Keys: slices.Compact(keys)}); err != nil {
			return err
		}
	}
	if len(change.revoked) > 0 {
		h.removing.Store(node, change.revoked)
		defer h.removing.Delete(node)
		if err = h.db.Transaction(func(tx *sql.Tx) error { return h.checkKeys(tx, change, member, remove) }); err != nil {
			return err
		}
		for _, key := range change.revoked {
			if _, err = remote(ctx, share, CommandRequest{Operation: "remove", Key: key}); err != nil {
				return err
			}
		}
	}
	return h.db.Transaction(func(tx *sql.Tx) error {
		if err := h.checkKeys(tx, change, member, remove); err != nil {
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
	shares, err := listShares(h.DB.SQL)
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

func (h *keyPool) cleanEntry(ctx context.Context, remote remoteCommand, node, entry, actor string) error {
	s, err := loadShare(h.db.SQL, node)
	if err == sql.ErrNoRows {
		return httpapi.NewError(404, "分享节点不存在")
	}
	if err != nil {
		return err
	}
	reply, err := remote(ctx, s, CommandRequest{Operation: "inspect"})
	if err != nil {
		return err
	}
	key, ok := reply.Keys[entry]
	if !ok {
		return httpapi.NewError(404, "公钥条目已不存在，请刷新")
	}
	h.removing.Store(node, []string{key})
	defer h.removing.Delete(node)
	current, err := loadShare(h.db.SQL, node)
	if err != nil {
		return err
	}
	if current != s {
		return httpapi.NewError(409, "分享节点已变化，请重新载入")
	}
	members, err := h.poolMembers(node)
	if err != nil {
		return err
	}
	if keyReferenced(members, key) {
		return httpapi.NewError(409, "该公钥已有使用者关联，不能按 free 清理")
	}
	if _, err = remote(ctx, s, CommandRequest{Operation: "clean", Entry: entry}); err != nil {
		return err
	}
	return h.db.Audit(actor, "bastion.key.clean", node+"/"+entry)
}
