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

	"project-alpha/internal/agent"
	"project-alpha/internal/assistant"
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
	linkRetries     map[string]bool // protected by linkMu
	linkWake        chan struct{}
	linkMu          sync.Mutex
	linkCancel      context.CancelFunc
	linkDone        chan struct{}
	Assistant       *assistant.Handler
	analysisCancel  context.CancelFunc
	analysisDone    chan struct{}
	Mihomo          *mihomo.Control
	mihomoLocal     *mihomo.Manager
	Updates         *updates.Manager
	updateTokenMu   sync.RWMutex
	releaseWake     chan struct{}
	releaseCancel   context.CancelFunc
	releaseDone     chan struct{}
	identity        string
	nodeMu          sync.Mutex
	nodesClosed     bool
	registryMu      sync.Mutex
	registryLinks   map[string]*registryLink
	Bastion         *bastion.Handler
	memberGates     sync.Map
	provisionWake   chan struct{}
	provisionCancel context.CancelFunc
	provisionDone   chan struct{}
	lockfile        *os.File
	DB              *platform.Database
	Members         *members.Handler
	client          *http.Client
	transport       *http.Transport
	agentMu         sync.Mutex
	agents          map[string]*agent.Handler
	gates           map[string]*sync.Mutex
	closed          bool
}

func NewControl(db *platform.Database) (*Control, error) {
	lock, err := db.LockService()
	if err != nil {
		return nil, err
	}
	if err := agent.Recover(db); err != nil {
		lock.Close()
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
	h := &Control{identity: identity, Updates: updateManager, DB: db, lockfile: lock, agents: map[string]*agent.Handler{}, gates: map[string]*sync.Mutex{}, Members: members.NewHandler(db), transport: transport, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	h.Assistant = assistant.New(db, h.assistantTool)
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
	h.initScheduledAnalysis()
	return h, nil
}

func (h *Control) Close() {
	if h.linkCancel != nil {
		h.linkCancel()
		<-h.linkDone
	}
	h.agentMu.Lock()
	if h.closed {
		h.agentMu.Unlock()
		return
	}
	h.closed = true
	handlers := make([]*agent.Handler, 0, len(h.agents))
	for _, handler := range h.agents {
		handlers = append(handlers, handler)
	}
	h.agentMu.Unlock()
	if h.Assistant != nil {
		h.Assistant.Close()
	}
	if h.analysisCancel != nil {
		h.analysisCancel()
		<-h.analysisDone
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
	for _, handler := range handlers {
		handler.Manager.Close()
	}
	if h.provisionCancel != nil {
		h.provisionCancel()
		<-h.provisionDone
	}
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
	if err == nil && n.ID != "" && info.ID == n.ID && info.ManagementProtocol == updates.Protocol {
		// Existing probes deliver rotations when a worker becomes reachable again.
		h.syncUpdateNode(ctx, n)
	}
	return info, err
}

func (h *Control) DispatchPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	if status, v, e := h.memberAssistant(w, r); status != 0 || e != nil {
		return status, v, e
	}
	if status, v, e := h.statusPublic(w, r); status != 0 || e != nil {
		return status, v, e
	}
	if status, v, e := h.memberPublic(w, r); status != 0 || e != nil {
		return status, v, e
	}
	return h.Members.DispatchPublic(w, r)
}

func (h *Control) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if r.URL.Path == "/api/assistant/cli" || r.URL.Path == "/api/assistant/cli/sync" {
		return h.dispatchChatCLI(w, r, user)
	}
	if strings.HasPrefix(r.URL.Path, "/api/assistant/") {
		return h.Assistant.Dispatch(w, r, user)
	}
	if strings.HasPrefix(r.URL.Path, "/api/mihomo/") {
		if h.Mihomo == nil {
			return 0, nil, httpapi.NewError(503, "代理管理未就绪")
		}
		return h.Mihomo.Dispatch(w, r, user)
	}
	if strings.HasPrefix(r.URL.Path, "/api/updates/") {
		return h.updateDispatch(w, r, user)
	}
	if r.URL.Path == "/api/agent/settings" {
		return agent.NewHandler(agent.NewStore(h.DB), nil).Dispatch(w, r, user)
	}
	if bastion.IsRoute(r.URL.Path) {
		status, value, err := h.Bastion.Dispatch(w, r, user)
		if err == nil && status >= 200 && status < 300 && r.Method != "GET" {
			err = h.queueChatCLI("", "")
		}
		return status, value, err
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
	fail := func(err error) (int, any, error) { return 0, nil, err }
	if r.Method != "GET" && user.Role != "admin" {
		return fail(httpapi.NewError(403, "此操作需要管理员权限"))
	}
	if r.URL.Path == link.ControlPath {
		return h.linkDispatch(w, r, user)
	}
	if r.URL.Path == "/api/cluster/overview" && r.Method == "GET" {
		return h.overview(r, user)
	}
	if r.URL.Path == "/api/cluster/scan-schedule" && r.Method == "POST" {
		return h.distributeScanSchedule(w, r, user)
	}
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
			return fail(err)
		}
		if len(parts) == 1 {
			switch r.Method {
			case "GET":
				return 200, n, nil
			case "PUT":
				return h.saveNode(w, r, user, n.ID)
			case "DELETE":
				h.nodeMu.Lock()
				defer h.nodeMu.Unlock()
				if h.nodesClosed {
					return fail(httpapi.NewError(503, "总控正在关闭"))
				}
				err = h.DB.Transaction(func(tx *sql.Tx) error {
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
					if _, err := tx.Exec("DELETE FROM mihomo_profiles WHERE target=?", n.ID); err != nil {
						return err
					}
					if _, err := tx.Exec("DELETE FROM mihomo_sync WHERE target=?", n.ID); err != nil {
						return err
					}
					if _, err := tx.Exec("DELETE FROM cluster_nodes WHERE id=?", n.ID); err != nil {
						return err
					}
					return platform.Audit(tx, user.Username, "cluster.node.remove", n.Name+" / "+n.ID)
				})
				if err == nil && n.Kind == "registry" {
					h.stopRegistry(n.ID)
				}
				return 200, map[string]bool{"ok": true}, err
			}
		}
		if len(parts) == 2 && parts[1] == "registration-link" && r.Method == "POST" {
			return h.registrationLink(w, r, n)
		}
		if len(parts) == 2 && parts[1] == "reconnect" && r.Method == "POST" {
			return h.reconnectNode(r, user, n.ID)
		}
		if len(parts) > 2 && parts[1] == "api" {
			if n.Kind != "worker" {
				return fail(httpapi.NewError(404, "registry 不提供计算节点操作"))
			}
			path := "/" + strings.Join(parts[1:], "/")
			info, e := h.probe(r.Context(), n)
			if e != nil {
				return fail(e)
			}
			if info.ID != n.ID || info.Protocol != Protocol {
				return fail(httpapi.NewError(409, "节点业务协议不一致，请在更新设置中统一版本；健康和更新功能仍可用"))
			}
			if agent.IsRoute(path) {
				return h.dispatchAgent(w, r, user, n, path)
			}
			if r.Method == "DELETE" && strings.HasPrefix(path, "/api/jobs/") && identifier.MatchString(strings.TrimPrefix(path, "/api/jobs/")) {
				return h.deleteRecord(r, user, n, strings.TrimPrefix(path, "/api/jobs/"))
			}
			if path == link.WorkerPath {
				return fail(httpapi.NewError(403, "请使用总控容器互联 API"))
			}
			if strings.HasPrefix(path, "/api/containers/members/") {
				return fail(httpapi.NewError(403, "请使用使用者资源 API"))
			}
			if !operational(path) {
				return fail(httpapi.NewError(404, "此接口不属于节点操作 API"))
			}
			if r.Method == "POST" && len(parts) == 5 && parts[2] == "containers" && (parts[4] == "delete" || parts[4] == "release") {
				h.linkMu.Lock()
				defer h.linkMu.Unlock()
				if err := h.checkLinkEndpoint(n.ID, parts[3]); err != nil {
					return fail(err)
				}
			}
			release, err := h.validateOwner(w, r, path, n.ID)
			if err != nil {
				return fail(err)
			}
			defer release()
			h.proxy(w, r, n, path, user)
			return 0, nil, nil
		}
	}
	return fail(httpapi.NewError(404, "接口不存在，请先选择节点"))
}

func (h *Control) saveNode(w http.ResponseWriter, r *http.Request, user platform.User, id string) (int, any, error) {
	h.nodeMu.Lock()
	defer h.nodeMu.Unlock()
	if h.nodesClosed {
		return 0, nil, httpapi.NewError(503, "总控正在关闭")
	}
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
	info, err := h.probe(r.Context(), n)
	if err != nil {
		return 0, nil, err
	}
	if id != "" && info.ID != id {
		return 0, nil, httpapi.NewError(409, "地址对应另一个节点；请将其作为新节点添加")
	}
	n.ID = info.ID
	err = h.DB.Transaction(func(tx *sql.Tx) error {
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
		return 0, nil, err
	}
	n, err = h.node(n.ID)
	if err == nil && n.Kind == "worker" {
		_ = h.syncGitHubToken(r.Context(), n)
		if e := h.queueChatCLI("", n.ID); e != nil {
			return 0, nil, e
		}
	}
	if err == nil && n.Kind == "registry" && (id == "" || n.URL != previous.URL || n.Token != previous.Token) {
		h.startRegistry(n)
	}
	status := 200
	if id == "" {
		status = 201
	}
	return status, n, err
}

// Owners are stable central member usernames, not platform login accounts.
func (h *Control) validateOwner(w http.ResponseWriter, r *http.Request, path, nodeID string) (release func(), err error) {
	release = func() {}
	defer func() {
		if err != nil {
			release()
		}
	}()
	if !(path == "/api/containers" && r.Method == "POST") && !(path == "/api/owners" && r.Method == "PUT") {
		return release, nil
	}
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return release, err
	}
	if path == "/api/owners" {
		if err := h.checkLinkEndpoint(nodeID, httpapi.FieldString(value, "container_id")); err != nil {
			return release, err
		}
	}
	owner := httpapi.FieldString(value, "owner")
	if owner != "" {
		var memberID string
		err = h.DB.SQL.QueryRow("SELECT id FROM members WHERE username=? AND status='active'", owner).Scan(&memberID)
		if err != nil && err != sql.ErrNoRows {
			return release, err
		}
		if err == sql.ErrNoRows {
			return release, httpapi.NewError(400, "所属用户必须是总控已登记的使用者标识")
		}
		gate := h.memberGate(memberID)
		if !gate.TryLock() {
			return release, httpapi.NewError(409, "使用者资源或权限正在修改，请稍后重试")
		}
		release = gate.Unlock
		if err := h.requireMemberNode(memberID, nodeID); err != nil {
			return release, err
		}
	} else if path == "/api/containers" {
		return release, httpapi.NewError(400, "请选择总控已登记的所属用户")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return release, err
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	return release, nil
}

func (h *Control) proxy(w http.ResponseWriter, r *http.Request, n Node, path string, user platform.User) {
	target, _ := url.Parse(n.URL)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Streaming and slow requests lose access when the central session or node
	// registration is revoked; reconnects always pass through platform auth.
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
		Transport: transport, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = target.Scheme
			p.Out.URL.Host = target.Host
			p.Out.URL.Path = path
			p.Out.URL.RawPath = ""
			p.Out.Host = target.Host
			// Only operational headers cross the trust boundary.
			p.Out.Header = make(http.Header)
			for _, key := range []string{"Content-Type", "If-None-Match", "Last-Event-ID", "Accept"} {
				if v := p.In.Header.Get(key); v != "" {
					p.Out.Header.Set(key, v)
				}
			}
			authenticate(p.Out, n, user)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if resp.StatusCode >= 200 && resp.StatusCode < 300 && ((r.Method == "POST" && (path == "/api/containers" || strings.HasPrefix(path, "/api/containers/") && !strings.HasPrefix(path, "/api/containers/services/"))) || (r.Method == "PUT" && path == "/api/owners")) {
				if err := h.queueChatCLI("", n.ID); err != nil {
					return err
				}
			}
			if resp.StatusCode == http.StatusUnauthorized {
				return fmt.Errorf("worker authentication rejected")
			}
			resp.Header.Del("Location")
			if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != 304 {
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
