package cluster

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sync"

	"project-alpha/internal/containers"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/nodecatalog"
	"project-alpha/internal/platform"

	link "project-alpha/internal/interconnect"
)

//go:embed interconnect.sql
var interconnectSchema string

func initializeInterconnect(tx *sql.Tx) error {
	_, err := tx.Exec(interconnectSchema)
	return err
}

type linkDelivery struct {
	Node
	Subnet     string                     `json:"subnet"`
	Desired    int64                      `json:"desired"`
	Applied    int64                      `json:"applied"`
	Error      string                     `json:"error,omitempty"`
	Capability link.Status                `json:"capability"`
	Candidates []containers.LinkCandidate `json:"candidates"`
}
type linkConnection struct {
	link.Connection
	Revision int64 `json:"revision"`
	Removing bool  `json:"removing"`
}
type linkView struct {
	Pool        netip.Prefix     `json:"pool"`
	Revision    int64            `json:"revision"`
	Nodes       []linkDelivery   `json:"nodes"`
	Endpoints   []link.Endpoint  `json:"endpoints"`
	Connections []linkConnection `json:"connections"`
}

// Read one coherent revision. The transaction is always released before
// contacting a worker, including for status and capability checks.
func (h *linkController) linkView() (linkView, error) {
	tx, err := h.DB.SQL.Begin()
	if err != nil {
		return linkView{}, err
	}
	defer tx.Rollback()
	return readLinkView(tx, h.catalog)
}

func readLinkView(tx *sql.Tx, catalog nodecatalog.Catalog) (linkView, error) {
	v := linkView{Nodes: []linkDelivery{}, Endpoints: []link.Endpoint{}, Connections: []linkConnection{}}
	var pool string
	if err := tx.QueryRow("SELECT pool,revision FROM link_settings").Scan(&pool, &v.Revision); err != nil {
		return v, err
	}
	var err error
	v.Pool, err = netip.ParsePrefix(pool)
	if err != nil {
		return v, err
	}
	nodes, err := catalog.ListTx(tx)
	if err != nil {
		return v, err
	}
	if err := v.loadWorkers(tx, nodes); err != nil {
		return v, err
	}
	rows, err := tx.Query("SELECT config,revision,removing FROM link_connections ORDER BY id")
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var l linkConnection
		var s string
		if err = rows.Scan(&s, &l.Revision, &l.Removing); err != nil {
			return v, err
		}
		if err = json.Unmarshal([]byte(s), &l.Connection); err != nil {
			return v, err
		}
		v.Connections = append(v.Connections, l)
	}
	return v, rows.Err()
}

func (v *linkView) loadWorkers(tx *sql.Tx, nodes []Node) error {
	v.Nodes = make([]linkDelivery, len(nodes))
	workers := make(map[string]*linkDelivery, len(nodes))
	for i, n := range nodes {
		v.Nodes[i].Node = n
		workers[n.ID] = &v.Nodes[i]
	}
	rows, err := tx.Query("SELECT node,subnet,desired,applied,error FROM link_nodes")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var l linkDelivery
		if err := rows.Scan(&l.ID, &l.Subnet, &l.Desired, &l.Applied, &l.Error); err != nil {
			return err
		}
		n := workers[l.ID]
		if n == nil {
			return fmt.Errorf("互联节点 %s 缺少计算节点记录", l.ID)
		}
		l.Node = n.Node
		*n = l
	}
	if err := rows.Err(); err != nil {
		return err
	}
	endpoints, err := tx.Query("SELECT node,container,ip,name,owner,removing FROM link_endpoints ORDER BY node,container")
	if err != nil {
		return err
	}
	defer endpoints.Close()
	for endpoints.Next() {
		var e link.Endpoint
		var ip string
		if err := endpoints.Scan(&e.Node, &e.Container, &ip, &e.Name, &e.Owner, &e.Removing); err != nil {
			return err
		}
		n := workers[e.Node]
		if n == nil {
			return fmt.Errorf("互联端点 %s 缺少计算节点记录", e.Node)
		}
		e.IP, err = netip.ParseAddr(ip)
		if err != nil {
			return err
		}
		e.Internal, err = netip.ParseAddr(n.InternalIP)
		if err != nil {
			return err
		}
		v.Endpoints = append(v.Endpoints, e)
	}
	return endpoints.Err()
}

func (v linkView) config(n linkDelivery) link.Config {
	subnet, _ := netip.ParsePrefix(n.Subnet)
	ip, _ := netip.ParseAddr(n.InternalIP)
	c := link.Config{Protocol: link.Protocol, Node: n.ID, Revision: n.Desired, Pool: v.Pool, Subnet: subnet, Internal: ip}
	// A worker without an interconnect IPv4 can only withdraw. This lets an
	// administrator release an unusable reservation through the normal ACK path.
	if !ip.Is4() {
		return c
	}
	refs := map[link.Ref]bool{}
	for _, l := range v.Connections {
		if l.Removing || !l.Enabled || (l.A.Node != n.ID && l.B.Node != n.ID) {
			continue
		}
		c.Connections = append(c.Connections, l.Connection)
		refs[l.A] = true
		refs[l.B] = true
	}
	for _, e := range v.Endpoints {
		if !e.Removing && (e.Node == n.ID || refs[e.Ref]) {
			c.Endpoints = append(c.Endpoints, e)
		}
	}
	return c
}

func (v linkView) hasTombstones() bool {
	return slices.ContainsFunc(v.Endpoints, func(e link.Endpoint) bool { return e.Removing }) ||
		slices.ContainsFunc(v.Connections, func(c linkConnection) bool { return c.Removing })
}

func (v linkView) retired(n linkDelivery) bool {
	return n.Desired > 0 && n.Desired == n.Applied &&
		!slices.ContainsFunc(v.Endpoints, func(e link.Endpoint) bool { return e.Node == n.ID }) &&
		!slices.ContainsFunc(v.Connections, func(c linkConnection) bool { return c.A.Node == n.ID || c.B.Node == n.ID })
}

func (h *linkController) linkActor() platform.User {
	return platform.User{ID: h.identity, Username: "interconnect-control", Role: "admin"}
}

func (h *linkController) linkInfo(ctx context.Context, n *linkDelivery, c link.Config) {
	var info struct {
		Candidates []containers.LinkCandidate `json:"candidates"`
		Error      string                     `json:"error"`
		Applied    int64                      `json:"applied"`
	}
	if err := h.call(ctx, n.Node, "GET", link.WorkerPath, nil, h.linkActor(), &info); err != nil {
		n.Capability.Error = err.Error()
		return
	}
	n.Candidates = info.Candidates
	if info.Error != "" {
		n.Error = info.Error
	}
	n.Applied = info.Applied
	if !c.Internal.Is4() {
		n.Capability.Error = "容器互联需要节点配置有效的内网 IPv4 地址"
		return
	}
	if err := h.call(ctx, n.Node, "POST", link.WorkerPath, link.Request{Operation: "check", Config: c}, h.linkActor(), &n.Capability); err != nil {
		n.Capability.Error = err.Error()
	}
}

func (h *linkController) linkStatus(ctx context.Context) (linkView, error) {
	v, err := h.linkView()
	if err != nil {
		return v, err
	}
	var wg sync.WaitGroup
	for i := range v.Nodes {
		c := v.config(v.Nodes[i])
		retired := v.retired(v.Nodes[i])
		wg.Go(func() {
			h.linkInfo(ctx, &v.Nodes[i], c)
			if retired {
				// A historical empty force replay can leave a worker error
				// after its withdrawal was already confirmed by the control.
				v.Nodes[i].Error = ""
			}
		})
	}
	wg.Wait()
	return v, nil
}

type linkChange struct {
	Action     string          `json:"action"`
	Revision   int64           `json:"revision"`
	Pool       netip.Prefix    `json:"pool"`
	Endpoint   link.Ref        `json:"endpoint"`
	Connection link.Connection `json:"connection"`
	ID         string          `json:"id"`
	Probe      link.Probe      `json:"probe"`
}

func (h *linkController) dispatch(w http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
	if u.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "容器互联需要管理员权限")
	}
	var op linkChange
	switch r.Method {
	case "GET":
		op.Action = "check"
	case "POST":
		if err := httpapi.DecodeBody(w, r, &op); err != nil {
			return 0, nil, err
		}
	default:
		return 0, nil, httpapi.NewError(405, "方法无效")
	}
	if err := h.beginRequest(); err != nil {
		return 0, nil, err
	}
	defer h.requests.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(h.ctx, cancel)
	defer stop()
	return h.change(ctx, op, u)
}

func (h *linkController) change(ctx context.Context, op linkChange, u platform.User) (int, any, error) {
	if op.Action == "check" {
		v, err := h.linkStatus(ctx)
		return 200, v, err
	}
	var err error
	switch op.Action {
	case "probe":
		return h.runProbe(ctx, op.Probe, u)
	case "retry":
		v, e := h.linkView()
		if e != nil {
			return 0, nil, e
		}
		err = h.DB.Audit(u.Username, "interconnect.retry", fmt.Sprint(v.Revision))
	default:
		err = h.linkChange(ctx, op, u)
	}
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	if err = h.deliverLinks(ctx, deliveryRequest{force: op.Action == "retry"}); err != nil {
		return 0, nil, err
	}
	v, err := h.linkStatus(ctx)
	return 200, v, err
}

func (h *linkController) runProbe(ctx context.Context, p link.Probe, u platform.User) (int, any, error) {
	v, err := h.linkView()
	if err != nil {
		return 0, nil, err
	}
	n, err := v.worker(p.From.Node)
	if err != nil {
		return 0, nil, httpapi.NewError(400, "源节点不存在")
	}
	var result link.Status
	err = h.call(ctx, n.Node, "POST", link.WorkerPath, link.Request{Operation: "probe", Config: v.config(n), Probe: p}, u, &result)
	if e := h.DB.Audit(u.Username, "interconnect.probe", fmt.Sprintf("%s → %s TCP %d", p.From.Container, p.To.Container, p.Port)); e != nil {
		return 0, nil, e
	}
	return 200, result, err
}

func checkLinkNode(tx *sql.Tx, id string) error {
	var linked bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM link_endpoints WHERE node=?)", id).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return httpapi.NewError(409, "请先退出节点上的互联端点")
	}
	return nil
}

func (h *linkController) checkLinkEndpoint(node, id string) error {
	var linked bool
	if err := h.DB.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM link_endpoints WHERE node=? AND container=?)", node, id).Scan(&linked); err != nil {
		return err
	}
	if linked {
		return httpapi.NewError(409, "请先完成容器互联清理")
	}
	return nil
}
