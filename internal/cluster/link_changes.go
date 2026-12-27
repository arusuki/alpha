package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"project-alpha/internal/containers"
	"project-alpha/internal/httpapi"
	link "project-alpha/internal/interconnect"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
)

func (v linkView) worker(id string) (linkDelivery, error) {
	for _, n := range v.Nodes {
		if n.ID == id {
			return n, nil
		}
	}
	return linkDelivery{}, errors.New("worker 不存在")
}

func (v linkView) checkPool(pool netip.Prefix) error {
	for _, n := range v.Nodes {
		if ip, err := netip.ParseAddr(n.InternalIP); err == nil && pool.Contains(ip) {
			return fmt.Errorf("地址池与节点 %s 的内网地址重叠", n.Name)
		}
	}
	return nil
}

type attachment struct {
	worker    Node
	candidate containers.LinkCandidate
}

func (h *linkController) prepareAttachment(ctx context.Context, v linkView, ref link.Ref) (attachment, error) {
	if !ref.Valid() {
		return attachment{}, errors.New("请选择完整容器身份")
	}
	n, err := v.worker(ref.Node)
	if err != nil {
		return attachment{}, err
	}
	ip, err := netip.ParseAddr(n.InternalIP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return attachment{}, errors.New("容器互联需要节点配置有效的内网 IPv4 地址")
	}
	h.linkInfo(ctx, &n, v.config(n))
	if n.Capability.Error != "" {
		return attachment{}, errors.New(n.Capability.Error)
	}
	for _, candidate := range n.Candidates {
		if candidate.ID == ref.Container {
			return attachment{worker: n.Node, candidate: candidate}, nil
		}
	}
	return attachment{}, errors.New("所选容器未接管或未使用本机 bridge")
}

func (h *linkController) linkChange(ctx context.Context, op linkChange, u platform.User) error {
	var ready attachment
	if op.Action == "attach" {
		if _, busy := h.mutations.LoadOrStore(op.Endpoint, true); busy {
			return errors.New("容器正在修改，请稍后重试")
		}
		defer h.mutations.Delete(op.Endpoint)
		v, err := h.linkView()
		if err != nil {
			return err
		}
		if v.Revision != op.Revision {
			return errors.New("配置版本已改变，请刷新后重试")
		}
		ready, err = h.prepareAttachment(ctx, v, op.Endpoint)
		if err != nil {
			return err
		}
	}
	return h.DB.Transaction(func(tx *sql.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A worker edit or a confirmed removal can change allocations without
		// incrementing the settings revision. Recheck both under the transaction.
		current, err := readLinkView(tx, h.catalog)
		if err != nil {
			return err
		}
		if current.Revision != op.Revision {
			return errors.New("配置版本已改变，请刷新后重试")
		}
		rev := current.Revision + 1
		affected, err := current.applyChange(tx, op, rev, ready)
		if err != nil {
			return err
		}
		for _, node := range affected {
			if _, err := tx.Exec("UPDATE link_nodes SET desired=?,error='' WHERE node=?", rev, node); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE link_settings SET revision=?", rev); err != nil {
			return err
		}
		return platform.Audit(tx, u.Username, "interconnect."+op.Action, fmt.Sprintf("v%d %s", rev, httpapi.JSONText(op)))
	})
}

func (v linkView) applyChange(tx *sql.Tx, op linkChange, rev int64, ready attachment) ([]string, error) {
	switch op.Action {
	case "settings":
		if !link.ValidPool(op.Pool) || len(v.Endpoints) != 0 {
			return nil, errors.New("请在接入容器前设置边界对齐的 IPv4 单播地址池（至少 /24）")
		}
		if err := v.checkPool(op.Pool); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM link_nodes"); err != nil {
			return nil, err
		}
		_, err := tx.Exec("UPDATE link_settings SET pool=?", op.Pool.String())
		return nil, err
	case "attach":
		return []string{op.Endpoint.Node}, v.attach(tx, rev, ready)
	case "detach":
		for _, l := range v.Connections {
			if l.A == op.Endpoint || l.B == op.Endpoint {
				return nil, errors.New("请先删除关联连接并等待两端确认")
			}
		}
		n, err := tx.Exec("UPDATE link_endpoints SET removing=1 WHERE node=? AND container=? AND removing=0", op.Endpoint.Node, op.Endpoint.Container)
		if err != nil {
			return nil, err
		}
		if count, e := n.RowsAffected(); e != nil || count != 1 {
			return nil, errors.New("端点不存在或已待撤销")
		}
		return []string{op.Endpoint.Node}, nil
	case "save", "disable", "delete":
		l, err := v.connection(op)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec("INSERT INTO link_connections VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET config=excluded.config,revision=excluded.revision,removing=excluded.removing", l.ID, httpapi.JSONText(l), rev, op.Action == "delete")
		return []string{l.A.Node, l.B.Node}, err
	default:
		return nil, errors.New("未知互联操作")
	}
}

func (v linkView) attach(tx *sql.Tx, rev int64, ready attachment) error {
	if err := v.checkPool(v.Pool); err != nil {
		return err
	}
	target, err := v.worker(ready.worker.ID)
	if err != nil {
		return err
	}
	if target.Node != ready.worker {
		return errors.New("节点信息已改变，请刷新后重试")
	}
	candidate := ready.candidate
	deleting, err := members.Deleting(tx, candidate.Owner)
	if err != nil {
		return err
	}
	if deleting {
		return errors.New("使用者资源正在回收")
	}
	subnet, err := netip.ParsePrefix(target.Subnet)
	if err != nil {
		used := map[string]bool{}
		for _, n := range v.Nodes {
			used[n.Subnet] = true
		}
		subnet, err = link.Allocate(v.Pool, 24, used)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO link_nodes(node,subnet,desired) VALUES(?,?,?)", target.ID, subnet.String(), rev); err != nil {
			return err
		}
	}
	used := map[string]bool{}
	for _, e := range v.Endpoints {
		used[e.Subnet().String()] = true
	}
	block, err := link.Allocate(subnet, 30, used)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO link_endpoints(node,container,ip,name,owner) VALUES(?,?,?,?,?)", target.ID, candidate.ID, link.Offset(block.Addr(), 2).String(), candidate.Name, candidate.Owner)
	return err
}

func (v linkView) connection(op linkChange) (link.Connection, error) {
	l := op.Connection
	id := op.ID
	if op.Action == "save" {
		id = l.ID
	}
	i := slices.IndexFunc(v.Connections, func(c linkConnection) bool { return c.ID == id })
	if i < 0 {
		if op.Action != "save" || id != "" {
			return l, errors.New("连接不存在")
		}
		l.ID = platform.RandomHex(16)
	} else {
		current := v.Connections[i]
		if current.Removing {
			return l, errors.New("连接正在撤销")
		}
		if op.Action != "save" {
			l = current.Connection
			l.Enabled = false
		} else if l.A != current.A || l.B != current.B {
			return l, errors.New("已保存连接的端点不可更换")
		}
	}
	if err := l.Validate(); err != nil {
		return l, err
	}
	for _, ref := range []link.Ref{l.A, l.B} {
		i := slices.IndexFunc(v.Endpoints, func(e link.Endpoint) bool { return e.Ref == ref && !e.Removing })
		if i < 0 {
			return l, errors.New("连接需要两个有效的接入端点")
		}
		if l.Enabled && !v.Endpoints[i].Internal.Is4() {
			return l, errors.New("启用连接需要两个端点都使用内网 IPv4 地址")
		}
	}
	return l, nil
}
