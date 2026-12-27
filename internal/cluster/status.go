package cluster

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"project-alpha/internal/bastion"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
)

type memberNodeResource struct {
	Allowed     bool   `json:"allowed"`
	Mode        string `json:"mode"`
	TargetID    string `json:"target_id"`
	NodeID      string `json:"node_id"`
	NodeName    string `json:"node_name"`
	State       string `json:"state"`
	ContainerID string `json:"container_id"`
	Name        string `json:"name"`
	Port        int    `json:"port"`
	InternalIP  string `json:"internal_ip"`
	Error       string `json:"error"`
	KeyState    string `json:"key_state"`
	KeyError    string `json:"key_error"`
}

type memberResourceView struct {
	sshKey   string
	MemberID string               `json:"member_id"`
	Status   string               `json:"status"`
	Access   bastion.Access       `json:"access"`
	Control  memberControlAccess  `json:"control"`
	Nodes    []memberNodeResource `json:"nodes"`
}

type memberControlAccess struct {
	StatusURL string `json:"status_url"`
}

type memberNodeStatus struct {
	CanReselect bool `json:"can_reselect,omitempty"`
	memberNodeResource
	Online          bool                 `json:"online"`
	ConnectionError string               `json:"connection_error,omitempty"`
	Host            string               `json:"host"`
	ContainerCount  int                  `json:"container_count"`
	ObservedAt      string               `json:"observed_at,omitempty"`
	Containers      []Container          `json:"containers"`
	Candidates      []containerCandidate `json:"candidates"`
	CandidatesError string               `json:"candidates_error,omitempty"`
}

var statusAPIRoute = regexp.MustCompile(`^/api/status/([a-z][a-z0-9_-]{2,31})(/containers|/login|/logout|/password|/keys|/gpu|/disk)?$`)

// statusPublic binds the username in both reads and applications to the login session's member.
// The HTML shell is public; a username alone never grants access to resources.
func (h *memberPortal) statusPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	runner := h.provision.runner
	parts := statusAPIRoute.FindStringSubmatch(r.URL.Path)
	if parts == nil {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	method := "POST"
	if parts[2] == "" || parts[2] == "/gpu" || parts[2] == "/disk" {
		method = "GET"
	}
	if r.Method != method {
		return 0, nil, httpapi.NewError(404, "接口不存在")
	}
	if parts[2] == "/login" {
		token, err := h.Members.Login(w, r, parts[1])
		return 200, map[string]string{"session_token": token}, err
	}
	store := runner.store
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer {
		return 0, nil, httpapi.NewError(401, "请使用注册时设置的密码登录")
	}
	user, err := members.SessionUser(runner.DB.SQL, token)
	if err != nil {
		return 0, nil, err
	}
	if user.Username != "member:"+parts[1] {
		return 0, nil, httpapi.NewError(403, "登录会话与页面使用者不匹配，请打开本人的状态页")
	}
	id := user.ID
	user.Role = "viewer"
	if parts[2] == "/gpu" {
		return h.memberQuery(r, user, token, "/api/gpu/overview", "GPU", "hours", "step", "end")
	}
	if parts[2] == "/disk" {
		return h.memberQuery(r, user, token, httpapi.MemberDiskPath, "磁盘", "container", "path", "offset", "source", "session", "after", "expand", "refresh", "usage")
	}
	if parts[2] == "/logout" {
		return 200, map[string]bool{"ok": true}, store.Logout(token)
	}
	if parts[2] == "/keys" {
		return h.changeMemberKeys(w, r, id)
	}
	if parts[2] == "/password" {
		var req struct {
			CurrentPassword string `json:"current_password"`
			Password        string `json:"password"`
		}
		if _, err := h.provision.beginMemberRequest(w, r, id, &req); err != nil {
			return 0, nil, err
		}
		defer h.provision.endMember(id)
		return 200, map[string]bool{"ok": true}, store.ChangePassword(id, req.CurrentPassword, req.Password)
	}
	if parts[2] == "/containers" {
		return h.dispatchMemberResource(w, r, id, "containers", false, id)
	}
	return h.memberStatus(r.Context(), id)
}

func (h *memberPortal) memberStatus(ctx context.Context, id string) (int, any, error) {
	runner := h.provision.runner
	resources, err := h.readMemberResources(id)
	if err != nil {
		return 0, nil, err
	}
	nodes, err := runner.nodes("worker")
	if err != nil {
		return 0, nil, err
	}
	allocations := make(map[string]memberNodeResource, len(resources.Nodes))
	for _, n := range resources.Nodes {
		allocations[n.NodeID] = n
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out := make([]memberNodeStatus, len(nodes))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, node := range nodes {
		wg.Go(func() {
			allocation, ok := allocations[node.ID]
			if !ok {
				allocation = memberNodeResource{NodeID: node.ID, State: "unallocated"}
			}
			allocation.NodeName = node.Name
			n := memberNodeStatus{memberNodeResource: allocation, Containers: []Container{}}
			defer func() { out[i] = n }()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				n.ConnectionError = "节点查询超时"
				return
			}
			info, e := runner.nodeInfo(ctx, node)
			if e != nil {
				n.ConnectionError = e.Error()
				return
			}
			if info.ID != node.ID {
				n.ConnectionError = "节点身份不匹配"
				return
			}
			n.Online = true
			if info.Protocol != Protocol {
				n.ConnectionError = "节点在线，业务协议不一致；请联系管理员更新"
				return
			}
			var inventory Inventory
			user := platform.User{ID: id, Username: "member:" + resources.Access.Username, Role: "viewer"}
			if err := runner.call(ctx, node, "GET", httpapi.InventoryPath, nil, user, &inventory); err != nil {
				n.ConnectionError = err.Error()
				return
			}
			n.Online = true
			n.ConnectionError = inventory.DockerError
			n.Host = inventory.Host
			n.ContainerCount = len(inventory.Containers)
			n.ObservedAt = inventory.ObservedAt

			// Only the caller's containers leave control, including containers
			// assigned by an administrator outside the registration workflow.
			for _, c := range inventory.Containers {
				if c.Owner == resources.Access.Username {
					n.Containers = append(n.Containers, c)
				}
			}
			n.Candidates = []containerCandidate{}
			missingAdoption := n.Mode == "adopt" && (n.State == "failed" || n.State == "ready") && len(n.Containers) == 0 && n.ConnectionError == ""
			if n.Allowed && (n.Mode == "" || missingAdoption) {
				candidates, err := runner.containerCandidates(ctx, node, resources.Access.Username)
				if err != nil {
					n.CandidatesError = err.Error()
					return
				}
				n.CanReselect = missingAdoption
				for i, candidate := range candidates {
					if candidate.ID == n.TargetID {
						n.CanReselect = false
					} else if missingAdoption && candidate.MemberID == id {
						// A lost reselect acknowledgement can leave the new candidate reserved for us.
						candidates[i].Claimed = false
						candidates[i].ClaimedBy = ""
					}
				}
				n.Candidates = publicCandidates(candidates)
			}
		})
	}
	wg.Wait()
	visible := []memberNodeStatus{}
	for _, n := range out {
		if n.Allowed || len(n.Containers) > 0 || n.State != "unallocated" {
			visible = append(visible, n)
		}
	}
	return 200, map[string]any{"member_id": id, "username": resources.Access.Username, "ssh_public_key": resources.sshKey, "control": resources.Control, "access": resources.Access, "nodes": visible, "checked_at": platform.Now()}, nil
}

func memberStatusURL(a bastion.Access) string {
	if a.ShareHost == "" || a.StatusPort == 0 {
		return ""
	}
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(a.ShareHost, strconv.Itoa(a.StatusPort)), Path: "/status/" + a.Username}).String()
}

func (h *memberPortal) memberResources(id string) (*memberResourceView, error) {
	v, err := h.readMemberResources(id)
	if err != nil {
		return nil, err
	}
	nodes := v.Nodes[:0]
	for _, n := range v.Nodes {
		if n.Allowed || n.State != "unallocated" {
			nodes = append(nodes, n)
		}
	}
	v.Nodes = nodes
	return v, nil
}

// Keep all node metadata until the caller can determine visibility. Status
// queries also discover administrator-assigned containers through inventory.
func (h *memberPortal) readMemberResources(id string) (*memberResourceView, error) {
	runner := h.provision.runner
	member, err := members.ReadIdentity(runner.DB.SQL, id)
	if err != nil {
		return nil, err
	}
	permissions, err := runner.store.NodePermissions(id)
	if err != nil {
		return nil, err
	}
	a, err := runner.bastion.Access(id)
	if err != nil {
		return nil, err
	}
	rows, err := runner.DB.SQL.Query(`SELECT n.id,n.name,COALESCE(a.state,'unallocated'),COALESCE(a.container_id,''),COALESCE(a.name,''),COALESCE(a.port,0),n.internal_ip,COALESCE(a.error,''),COALESCE(a.mode,''),COALESCE(a.target_id,''),COALESCE(k.state,''),COALESCE(k.error,'') FROM cluster_nodes n LEFT JOIN member_node_resources a ON a.node_id=n.id AND a.member_id=? LEFT JOIN member_key_sync k ON k.node_id=n.id AND k.member_id=? WHERE n.kind='worker' ORDER BY n.created_at,n.id`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	v := &memberResourceView{sshKey: member.SSHKey, MemberID: id, Status: member.Status, Access: a, Control: memberControlAccess{StatusURL: memberStatusURL(a)}, Nodes: []memberNodeResource{}}
	for rows.Next() {
		var n memberNodeResource
		if err = rows.Scan(&n.NodeID, &n.NodeName, &n.State, &n.ContainerID, &n.Name, &n.Port, &n.InternalIP, &n.Error, &n.Mode, &n.TargetID, &n.KeyState, &n.KeyError); err != nil {
			return nil, err
		}
		n.Allowed = permissions.Allows(n.NodeID)
		v.Nodes = append(v.Nodes, n)
	}
	return v, rows.Err()
}
