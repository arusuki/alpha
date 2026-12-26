package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"project-alpha/internal/bastion"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/mihomo"
	"project-alpha/internal/platform"
	"project-alpha/internal/registry"
	"project-alpha/internal/updates"

	link "project-alpha/internal/interconnect"
)

type Control struct {
	closeOnce     sync.Once
	linkMutations sync.Map        // link.Ref being deleted, released or reassigned
	linkRetries   map[string]bool // protected by linkMu
	linkWake      chan struct{}
	linkMu        sync.Mutex
	linkCancel    context.CancelFunc
	linkDone      chan struct{}
	Mihomo        *mihomo.Control
	mihomoLocal   *mihomo.Manager
	Updates       *updates.Manager
	tokenFlights  sync.Map
	failedTokens  sync.Map
	releaseWake   chan struct{}
	releaseCancel context.CancelFunc
	releaseDone   chan struct{}
	identity      string
	nodeMu        sync.Mutex
	nodesClosed   bool
	registryMu    sync.Mutex
	registryLinks map[string]*registryLink
	Bastion       *bastion.Handler
	memberProvision
	lockfile  *os.File
	DB        *platform.Database
	Members   *members.Handler
	client    *http.Client
	transport *http.Transport
}

func NewControl(db *platform.Database) (*Control, error) {
	lock, err := db.LockService()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 50 * time.Second, IdleConnTimeout: 60 * time.Second, MaxIdleConns: 128, MaxIdleConnsPerHost: 8,
	}
	identity, err := db.CheckMode("control")
	if err != nil {
		transport.CloseIdleConnections()
		lock.Close()
		return nil, err
	}
	updateManager, err := updates.New(db.Directory, "control", identity)
	if err != nil {
		transport.CloseIdleConnections()
		lock.Close()
		return nil, err
	}
	h := &Control{identity: identity, Updates: updateManager, DB: db, lockfile: lock, transport: transport, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if err := h.initProvision(); err != nil {
		transport.CloseIdleConnections()
		lock.Close()
		return nil, err
	}
	h.initReleaseDelivery()
	if err := h.initRegistryLinks(); err != nil {
		h.Close()
		return nil, err
	}
	h.mihomoLocal, err = mihomo.New(db)
	if err != nil {
		h.Close()
		return nil, err
	}
	h.Mihomo = mihomo.NewControl(db, h.mihomoLocal, func() ([]mihomo.Target, error) {
		nodes, err := h.nodes("")
		targets := []mihomo.Target{{ID: "control", Name: "本机总控", Role: "control"}}
		for _, n := range nodes {
			targets = append(targets, mihomo.Target{ID: n.ID, Name: n.Name, Role: n.Kind})
		}
		return targets, err
	}, func(ctx context.Context, target mihomo.Target, method, path string, body, out any) error {
		n, err := h.node(target.ID)
		if err != nil {
			return err
		}
		return h.call(ctx, n, method, path, body, platform.User{ID: h.identity, Username: "mihomo-control", Role: "admin"}, out)
	})
	ctx, cancel := context.WithCancel(context.Background())
	h.linkCancel = cancel
	h.linkDone = make(chan struct{})
	h.linkRetries = make(map[string]bool)
	h.linkWake = make(chan struct{}, 1)
	go h.linkRecovery(ctx)
	return h, nil
}

func (h *Control) Close() { h.closeOnce.Do(h.shutdown) }

func (h *Control) shutdown() {
	h.stopProvision()
	if h.linkCancel != nil {
		h.linkCancel()
		<-h.linkDone
	}
	if h.Mihomo != nil {
		h.Mihomo.Close()
	}
	if h.mihomoLocal != nil {
		h.mihomoLocal.Close()
	}
	if h.releaseCancel != nil {
		h.releaseCancel()
	}
	h.closeRegistryLinks()
	if h.releaseDone != nil {
		<-h.releaseDone
	}
	h.Updates.Close()
	h.transport.CloseIdleConnections()
	h.lockfile.Close()
}

func authenticate(r *http.Request, n Node, user platform.User) {
	r.Header.Set("Authorization", "Bearer "+n.Token)
	r.Header.Set("X-Alpha-Node", n.ID)
	raw, _ := json.Marshal(user)
	r.Header.Set("X-Alpha-User", string(raw))
}

func (h *Control) probe(ctx context.Context, n Node) (Info, error) {
	info, err := h.nodeInfo(ctx, n)
	if err == nil && n.ID != "" && info.ID == n.ID && info.ManagementProtocol == updates.Protocol {
		_, pending := h.failedTokens.Load(n.ID)
		if pending || len(h.Updates.PendingForNode(n.ID)) > 0 {
			h.wakeReleaseDelivery()
		}
	}
	return info, err
}

func (h *Control) nodeInfo(ctx context.Context, n Node) (Info, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var info Info
	path, protocol := "/api/worker/info", Protocol
	if n.Kind == "registry" {
		path, protocol = registry.InfoPath, registry.Protocol
	}
	err := h.call(ctx, n, "GET", path, nil, platform.User{}, &info)
	if err == nil && (info.Mode != n.Kind || (info.Protocol != protocol && info.ManagementProtocol != updates.Protocol) || !identifier.MatchString(info.ID)) {
		err = httpapi.NewError(409, "目标不是支持当前协议的 "+n.Kind)
	}
	return info, err
}

func (h *Control) ShareEntrance(host, port string) (bool, error) {
	return bastion.ShareEntrance(h.DB.SQL, host, port)
}

func (h *Control) DispatchPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	if strings.HasPrefix(r.URL.Path, "/api/status/") {
		return h.statusPublic(w, r)
	}
	if strings.HasPrefix(r.URL.Path, "/api/members/me/") {
		return h.memberPublic(w, r)
	}
	return h.Members.DispatchPublic(w, r)
}

func (h *Control) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if strings.HasPrefix(r.URL.Path, "/api/mihomo/") {
		if h.Mihomo == nil {
			return 0, nil, httpapi.NewError(503, "代理管理未就绪")
		}
		return h.Mihomo.Dispatch(w, r, user)
	}
	if strings.HasPrefix(r.URL.Path, "/api/updates/") {
		return h.updateDispatch(w, r, user)
	}
	if bastion.IsRoute(r.URL.Path) {
		return h.Bastion.Dispatch(w, r, user)
	}
	if id, action, ok := memberAdminRoute(r.URL.Path); ok {
		if user.Role != "admin" {
			return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
		}
		if action == "node-permissions" {
			return h.memberNodePermissions(w, r, id, user.Username)
		}
		if action == "password" {
			return h.resetMemberPassword(w, r, id, user)
		}
		return h.dispatchMemberResource(w, r, id, action, true, user.Username)
	}
	if members.IsRoute(r.URL.Path) {
		return h.Members.Dispatch(w, r, user)
	}
	if r.Method != "GET" && user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
	}
	if r.URL.Path == link.ControlPath {
		return h.linkDispatch(w, r, user)
	}
	if r.URL.Path == "/api/cluster/overview" && r.Method == "GET" {
		return h.overview(r, user)
	}
	return dispatchNodes(h, w, r, user)
}

func dispatchNodes(h *Control, w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if r.URL.Path == "/api/cluster/nodes" {
		if r.Method == "GET" {
			nodes, err := h.nodes("")
			return 200, map[string]any{"nodes": nodes}, err
		}
		if r.Method == "POST" {
			return h.saveNode(w, r, user, "")
		}
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/cluster/nodes/"), "/")
	if strings.HasPrefix(r.URL.Path, "/api/cluster/nodes/") && len(parts) > 0 && identifier.MatchString(parts[0]) {
		n, err := h.node(parts[0])
		if err != nil {
			return 0, nil, err
		}
		if len(parts) == 1 {
			switch r.Method {
			case "GET":
				return 200, n, nil
			case "PUT":
				return h.saveNode(w, r, user, n.ID)
			case "DELETE":
				return removeNode(h, n, user)
			}
		}
		if len(parts) == 2 && parts[1] == "registration-link" && r.Method == "POST" {
			return h.registrationLink(w, r, n)
		}
		if len(parts) == 2 && parts[1] == "reconnect" && r.Method == "POST" {
			return h.reconnectNode(r, user, n.ID)
		}
		if len(parts) > 2 && parts[1] == "api" {
			return 0, nil, proxyOperation(h, w, r, user, n, parts)
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在，请先选择节点")
}

func removeNode(h *Control, n Node, user platform.User) (int, any, error) {
	h.nodeMu.Lock()
	defer h.nodeMu.Unlock()
	if h.nodesClosed {
		return 0, nil, httpapi.NewError(503, "总控正在关闭")
	}
	err := h.DB.Transaction(func(tx *sql.Tx) error {
		if err := checkLinkNode(tx, n.ID); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM member_node_resources WHERE node_id=?", n.ID).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return httpapi.NewError(409, "节点仍有使用者资源记录，请先回收关联使用者资源")
		}
		if _, err := tx.Exec("DELETE FROM member_key_sync WHERE node_id=?", n.ID); err != nil {
			return err
		}
		if err := mihomo.RemoveTarget(tx, n.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM cluster_nodes WHERE id=?", n.ID); err != nil {
			return err
		}
		return platform.Audit(tx, user.Username, "cluster.node.remove", n.Name+" / "+n.ID)
	})
	if err == nil {
		h.failedTokens.Delete(n.ID)
		if n.Kind == "registry" {
			h.stopRegistry(n.ID)
		}
	}
	return 200, map[string]bool{"ok": true}, err
}

func proxyOperation(h *Control, w http.ResponseWriter, r *http.Request, user platform.User, n Node, parts []string) error {
	if n.Kind != "worker" {
		return httpapi.NewError(404, "registry 不提供计算节点操作")
	}
	path := "/" + strings.Join(parts[1:], "/")
	info, e := h.probe(r.Context(), n)
	if e != nil {
		return e
	}
	if info.ID != n.ID || info.Protocol != Protocol {
		return httpapi.NewError(409, "节点业务协议不一致，请在更新设置中统一版本；健康和更新功能仍可用")
	}
	if path == link.WorkerPath {
		return httpapi.NewError(403, "请使用总控容器互联 API")
	}
	if strings.HasPrefix(path, httpapi.MemberContainerPrefix) {
		return httpapi.NewError(403, "请使用使用者资源 API")
	}
	if !operational(path) {
		return httpapi.NewError(404, "此接口不属于节点操作 API")
	}
	owner, container, err := proxyOwner(w, r, path)
	if err != nil {
		return err
	}
	if r.Method == "POST" && len(parts) == 5 && parts[2] == "containers" && (parts[4] == "delete" || parts[4] == "release") {
		container = parts[3]
	}
	if container != "" {
		ref := link.Ref{Node: n.ID, Container: container}
		if _, busy := h.linkMutations.LoadOrStore(ref, true); busy {
			return httpapi.NewError(409, "容器正在修改，请稍后重试")
		}
		defer h.linkMutations.Delete(ref)
		h.linkMu.Lock()
		err = h.checkLinkEndpoint(n.ID, container)
		h.linkMu.Unlock()
		if err != nil {
			return err
		}
	}
	if owner != "" {
		member, ctx, err := h.validateOwner(r.Context(), owner, n.ID)
		if err != nil {
			return err
		}
		defer h.endMember(member)
		r = r.WithContext(ctx)
	}
	h.proxy(w, r, n, path, user)
	return nil
}

func (h *Control) saveNode(w http.ResponseWriter, r *http.Request, user platform.User, id string) (int, any, error) {
	var value nodeInput
	var previous Node
	if err := httpapi.DecodeBody(w, r, &value); err != nil {
		return 0, nil, err
	}
	if id != "" {
		n, err := h.node(id)
		if err != nil {
			return 0, nil, err
		}
		if value.Kind != n.Kind {
			return 0, nil, httpapi.NewError(400, "不能更改已有节点的类型，请添加新节点")
		}
		if value.Token == "" {
			value.Token = n.Token
		}
		previous = n
	}
	if err := value.validate(); err != nil {
		return 0, nil, err
	}
	n := Node{Kind: value.Kind, ID: id, Name: value.Name, URL: value.URL, InternalIP: value.InternalIP, Token: value.Token, CreatedAt: platform.Now()}
	info, err := h.nodeInfo(r.Context(), n)
	if err != nil {
		return 0, nil, err
	}
	if id != "" && info.ID != id {
		return 0, nil, httpapi.NewError(409, "地址对应另一个节点；请将其作为新节点添加")
	}
	n.ID = info.ID
	saved, err := h.commitNode(n, previous, user)
	if err != nil {
		return 0, nil, err
	}
	if saved.Kind == "worker" {
		_ = h.syncGitHubToken(r.Context(), saved)
	}
	if id == "" {
		return 201, saved, nil
	}
	return 200, saved, nil
}

func (h *Control) commitNode(n, previous Node, user platform.User) (Node, error) {
	h.nodeMu.Lock()
	defer h.nodeMu.Unlock()
	if h.nodesClosed {
		return Node{}, httpapi.NewError(503, "总控正在关闭")
	}
	id := previous.ID
	if id != "" {
		current, err := h.node(id)
		if err != nil {
			return Node{}, err
		}
		if current != previous {
			return Node{}, httpapi.NewError(409, "节点已变更，请刷新后重试")
		}
	}
	err := h.DB.Transaction(func(tx *sql.Tx) error {
		var err error
		action := "cluster.node.update"
		if id == "" {
			var count int
			if err = tx.QueryRow("SELECT count(*) FROM cluster_nodes").Scan(&count); err != nil {
				return err
			}
			if count >= 128 {
				return httpapi.NewError(409, "最多可添加 128 个节点")
			}
			_, err = tx.Exec("INSERT INTO cluster_nodes VALUES(?,?,?,?,?,?,?)", n.ID, n.Name, n.URL, n.Token, n.CreatedAt, n.Kind, n.InternalIP)
			action = "cluster.node.add"
		} else {
			if previous.InternalIP != n.InternalIP {
				if err := checkLinkNode(tx, id); err != nil {
					return err
				}
				// No endpoint remains. Retire the old address binding before using the new NIC.
				if _, err := tx.Exec("DELETE FROM link_nodes WHERE node=?", id); err != nil {
					return err
				}
			}
			result, e := tx.Exec("UPDATE cluster_nodes SET name=?,url=?,token=?,internal_ip=? WHERE id=?", n.Name, n.URL, n.Token, n.InternalIP, id)
			err = e
			if err == nil {
				count, e := result.RowsAffected()
				if e != nil {
					return e
				}
				if count != 1 {
					return httpapi.NewError(404, "节点已移除")
				}
			}
		}
		if platform.IsConstraint(err) {
			return httpapi.NewError(409, "该节点或地址已经添加")
		}
		if err != nil {
			return err
		}
		return platform.Audit(tx, user.Username, action, n.Name+" / "+n.ID)
	})
	if err != nil {
		return Node{}, err
	}
	n, err = h.node(n.ID)
	if err == nil && n.Kind == "registry" && (id == "" || n.URL != previous.URL || n.Token != previous.Token) {
		h.startRegistry(n)
	}
	return n, err
}

// Owners are stable central member usernames, not platform login accounts.
func proxyOwner(w http.ResponseWriter, r *http.Request, path string) (owner, container string, err error) {
	if !(path == httpapi.ContainersPath && r.Method == "POST") && !(path == httpapi.OwnersPath && r.Method == "PUT") {
		return "", "", nil
	}
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return "", "", err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	owner = httpapi.FieldString(value, "owner")
	if path == httpapi.OwnersPath {
		return owner, httpapi.FieldString(value, "container_id"), nil
	}
	if owner == "" {
		return "", "", httpapi.NewError(400, "请选择总控已登记的所属用户")
	}
	return owner, "", nil
}

func (h *Control) validateOwner(ctx context.Context, owner, nodeID string) (string, context.Context, error) {
	var id string
	err := h.DB.SQL.QueryRow("SELECT id FROM members WHERE username=? AND status='active'", owner).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil, httpapi.NewError(400, "所属用户必须是总控已登记的使用者标识")
	}
	if err != nil {
		return "", nil, err
	}
	ctx, err = h.beginMember(ctx, id)
	if err != nil {
		return "", nil, err
	}
	status, err := memberStatus(h.DB, id)
	if err == nil && status != "active" {
		err = httpapi.NewError(409, "使用者正在删除")
	}
	if err == nil {
		err = h.requireMemberNode(id, nodeID)
	}
	if err != nil {
		h.endMember(id)
		return "", nil, err
	}
	return id, ctx, nil
}

func (h *Control) proxy(w http.ResponseWriter, r *http.Request, n Node, path string, user platform.User) {
	target, _ := url.Parse(n.URL)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Revoke long-running operations when the session or node changes.
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				session, err := h.DB.Session(httpapi.SessionToken(r))
				current, nodeErr := h.node(n.ID)
				if err != nil || session.User != user || nodeErr != nil || current.URL != n.URL || current.Token != n.Token {
					cancel()
					return
				}
			}
		}
	}()
	transport := h.transport
	if strings.HasPrefix(path, "/api/containers/services/") && r.Method != "GET" {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Minute))
		transport = h.transport.Clone()
		transport.ResponseHeaderTimeout = 5*time.Minute + 10*time.Second
		defer transport.CloseIdleConnections()
	}
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = target.Scheme
			p.Out.URL.Host = target.Host
			p.Out.URL.Path = path
			p.Out.URL.RawPath = ""
			p.Out.Host = target.Host
			// Only operational headers cross the trust boundary.
			p.Out.Header = make(http.Header)
			for _, key := range []string{"Content-Type", "Accept"} {
				if v := p.In.Header.Get(key); v != "" {
					p.Out.Header.Set(key, v)
				}
			}
			authenticate(p.Out, n, user)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if resp.StatusCode == http.StatusUnauthorized {
				return fmt.Errorf("worker authentication rejected")
			}
			resp.Header.Del("Location")
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return fmt.Errorf("worker redirect rejected")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, httpapi.NewError(502, "节点请求失败，请检查节点连接；修改操作请刷新核实结果后再重试"))
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}
