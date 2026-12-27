package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"project-alpha/internal/members"
	"project-alpha/internal/platform"
	"project-alpha/internal/registry"
)

func TestInvitationNodePermissionsAndDeferredContainers(t *testing.T) {
	f := setup(t)
	var allocations atomic.Int32
	module := moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		if r.URL.Path == "/api/containers/candidates" {
			return 200, map[string]any{"containers": []containerCandidate{}}, nil
		}
		if strings.HasPrefix(r.URL.Path, "/api/containers/members/") {
			allocations.Add(1)
			return 200, map[string]any{"id": strings.Repeat("c", 64), "name": "workspace", "port": 2222}, nil
		}
		return 200, map[string]bool{"ok": true}, nil
	})
	a, as := worker(t, strings.Repeat("a", 32), Inventory{}, module)
	add(t, f, a, as, "Allowed")
	b, bs := worker(t, strings.Repeat("b", 32), Inventory{}, module)
	add(t, f, b, bs, "Forbidden")
	store := f.control.accounts.provision.runner.store
	p := members.NodePermissions{NodeIDs: []string{a.ID}}
	invite, err := store.CreateInvitation("limited", 2, "admin", p)
	if err != nil {
		t.Fatal(err)
	}
	options, err := f.control.RegistryDispatch(context.Background(), registry.Request{Action: "options", Invitation: invite.Code, Body: json.RawMessage(`{"username":"alice"}`)})
	if err != nil {
		t.Fatal(err)
	}
	nodes := options.(map[string]any)["nodes"].([]nodeChoices)
	if len(nodes) != 1 || nodes[0].NodeID != a.ID {
		t.Fatal("unauthorized registration options", nodes)
	}
	w := selfCall(f, "POST", "/api/members/registration-options", "", map[string]string{"invitation_code": invite.Code, "username": "alice"})
	requireStatus(t, w, 200)
	if strings.Contains(w.Body.String(), b.ID) {
		t.Fatal("public options leaked unauthorized node")
	}
	req := members.Registration{Username: "alice", Password: "Member-password-123", SSHKey: resourceTestKey, InvitationCode: invite.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}}
	for _, mode := range []string{"create", "skip", "adopt"} {
		choice := members.ContainerChoice{NodeID: b.ID, Mode: mode}
		if mode == "adopt" {
			choice.ContainerID = strings.Repeat("d", 64)
		}
		req.Containers = []members.ContainerChoice{choice}
		if _, err = store.RegisterWith(req, f.control.accounts.provision.runner.reserveRegistration); err == nil {
			t.Fatal("registered unauthorized node", mode)
		}
	}
	var used int
	if err = f.db.SQL.QueryRow("SELECT used FROM member_invitations WHERE id=?", invite.ID).Scan(&used); err != nil || used != 0 {
		t.Fatal("failed registration consumed invitation", err)
	}
	req.Containers = []members.ContainerChoice{{NodeID: a.ID, Mode: "skip"}}
	token := strings.Repeat("e", 64)
	m, err := f.control.accounts.Members.RegisterRegistry(t.Context(), req, token)
	if err != nil {
		t.Fatal(err)
	}
	awaitIdle(t, f, m.ID)
	if allocations.Load() != 0 {
		t.Fatal("skip allocated a container")
	}
	if _, err = f.control.accounts.Members.RegisterRegistry(t.Context(), req, token); err != nil {
		t.Fatal("idempotent skip registration", err)
	}
	req.Containers[0].Mode = "create"
	if _, err = f.control.accounts.Members.RegisterRegistry(t.Context(), req, token); err == nil {
		t.Fatal("retry changed registration")
	}
	awaitIdle(t, f, m.ID)
	for _, mode := range []string{"create", "adopt"} {
		body := map[string]string{"node_id": b.ID, "mode": mode}
		if mode == "adopt" {
			body["container_id"] = strings.Repeat("d", 64)
		}
		requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, body), 403)
		requireStatus(t, f.request(t, "POST", "/api/members/"+m.ID+"/containers", body), 403)
	}
	requireStatus(t, f.request(t, "POST", "/api/cluster/nodes/"+b.ID+"/api/containers", map[string]string{"owner": "alice"}), 403)
	requireStatus(t, f.request(t, "PUT", "/api/cluster/nodes/"+b.ID+"/api/owners", map[string]string{"owner": "alice", "container_id": strings.Repeat("d", 64)}), 403)
	requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, map[string]string{"node_id": a.ID, "mode": "create"}), 200)
	awaitIdle(t, f, m.ID)
	if allocations.Load() != 1 {
		t.Fatal("deferred allocation did not run exactly once")
	}
	path := "/api/members/" + m.ID + "/node-permissions"
	requireStatus(t, f.request(t, "PUT", path, members.NodePermissions{NodeIDs: []string{strings.Repeat("9", 32)}}), 400)
	if _, err = f.db.SQL.Exec("CREATE TRIGGER reject_permission_audit BEFORE INSERT ON audit WHEN NEW.action='member.node_permissions' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, f.request(t, "PUT", path, members.NodePermissions{NodeIDs: []string{}}), 500)
	if err := f.control.accounts.provision.runner.requireMemberNode(m.ID, a.ID); err != nil {
		t.Fatal("rolled-back permission write took effect", err)
	}
	if _, err = f.db.SQL.Exec("DROP TRIGGER reject_permission_audit"); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, f.request(t, "PUT", path, members.NodePermissions{NodeIDs: []string{}}), 200)
	requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, map[string]string{"node_id": a.ID, "mode": "create"}), 403)
	resources, err := f.control.accounts.memberResources(m.ID)
	if err != nil || len(resources.Nodes) != 1 || resources.Nodes[0].Allowed || resources.Nodes[0].ContainerID == "" {
		t.Fatal("revocation lost existing container", resources, err)
	}
	if allocations.Load() != 1 {
		t.Fatal("unauthorized allocation reached worker")
	}
	if _, err = f.db.SQL.Exec("INSERT INTO member_node_resources(member_id,node_id,state,updated_at) VALUES(?,?,'pending',?)", m.ID, b.ID, platform.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.accounts.provision.beginMember(t.Context(), m.ID); err != nil {
		t.Fatal(err)
	}
	err = f.control.accounts.provision.runner.applyMemberNode(context.Background(), m.ID, b.ID, "alice", resourceTestKey, false)
	f.control.accounts.provision.endMember(m.ID)
	if err == nil || allocations.Load() != 1 {
		t.Fatal("revoked queued allocation reached worker", err)
	}
	var pendingState string
	if err = f.db.SQL.QueryRow("SELECT state FROM member_node_resources WHERE member_id=? AND node_id=?", m.ID, b.ID).Scan(&pendingState); err != nil || pendingState != "failed" {
		t.Fatal("revoked work was not marked failed", err)
	}
	requireStatus(t, f.request(t, "PUT", path, members.NodePermissions{AllNodes: true, NodeIDs: []string{}}), 200)
	if err = f.control.accounts.provision.runner.requireMemberNode(m.ID, b.ID); err != nil {
		t.Fatal("grant did not take effect", err)
	}
	// Invitation permissions are copied at registration, independently of later edits or deletion.
	if err = store.DeleteInvitation(invite.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err = f.control.accounts.provision.runner.requireMemberNode(m.ID, b.ID); err != nil {
		t.Fatal("invitation deletion removed member permissions", err)
	}
}

func TestRegistrationWithNoAuthorizedNodes(t *testing.T) {
	f := setup(t)
	store := f.control.accounts.provision.runner.store
	i, err := store.CreateInvitation("no containers", 1, "admin", members.NodePermissions{NodeIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.control.accounts.Members.RegisterRegistry(t.Context(), members.Registration{Username: "alice", Password: "Member-password-123", SSHKey: resourceTestKey, InvitationCode: i.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}, Containers: []members.ContainerChoice{}}, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	awaitIdle(t, f, m.ID)
	w := f.request(t, "GET", "/api/members/"+m.ID+"/node-permissions", nil)
	requireStatus(t, w, 200)
	if strings.Contains(w.Body.String(), `"all_nodes":true`) {
		t.Fatal("empty policy granted all nodes")
	}
	f.user.Role = "viewer"
	_, _, err = f.control.Dispatch(nil, httptest.NewRequest("PUT", "/api/members/"+m.ID+"/node-permissions", nil), f.user)
	if err == nil {
		t.Fatal("viewer changed permissions")
	}
}

func TestRevokedManualContainerPreservesNodeMetadata(t *testing.T) {
	f := setup(t)
	id, resourceToken := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	token := statusLogin(t, f, "alice", "Member-password-123")
	var candidateCalls atomic.Int32
	module := moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		if r.URL.Path == "/api/containers/candidates" {
			candidateCalls.Add(1)
			return 200, map[string]any{"containers": []containerCandidate{{ID: strings.Repeat("c", 64), Name: "candidate", Owner: "bob", MemberID: strings.Repeat("9", 32)}}}, nil
		}
		return 200, map[string]bool{"ok": true}, nil
	})
	container := Container{ID: strings.Repeat("d", 64), Name: "manually-assigned", Owner: "alice", Managed: true}
	node, server := worker(t, strings.Repeat("a", 32), Inventory{Containers: []Container{container}}, module)
	add(t, f, node, server, "Manual worker")
	other, otherServer := worker(t, strings.Repeat("b", 32), Inventory{Containers: []Container{{ID: strings.Repeat("e", 64), Name: "other-container", Owner: "bob", Managed: true}}}, module)
	add(t, f, other, otherServer, "Other worker")
	awaitIdle(t, f, id)
	// Administrator assignments have no member_node_resources slot, but key
	// synchronization still records results for the member's existing containers.
	if _, err := f.db.SQL.Exec("INSERT INTO member_key_sync(member_id,node_id,state,error) VALUES(?,?,'failed','key delivery failed')", id, node.ID); err != nil {
		t.Fatal(err)
	}
	readStatus := func() []memberNodeStatus {
		t.Helper()
		response := selfCall(f, "GET", "/api/status/alice", token, nil)
		requireStatus(t, response, 200)
		var view struct {
			Nodes []memberNodeStatus `json:"nodes"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view.Nodes
	}
	before := readStatus()
	if len(before) != 2 || candidateCalls.Load() != 2 {
		t.Fatal("authorized nodes or candidates missing", before, candidateCalls.Load())
	}
	for _, n := range before {
		if len(n.Candidates) != 1 || n.Candidates[0].MemberID != "" || !n.Candidates[0].Claimed || n.Candidates[0].ClaimedBy != "bob" || n.Candidates[0].Owner != "bob" {
			t.Fatal("status must keep names but omit candidate member IDs")
		}
	}
	requireStatus(t, f.request(t, "PUT", "/api/members/"+id+"/node-permissions", members.NodePermissions{NodeIDs: []string{}}), 200)
	after := readStatus()
	if len(after) != 1 || after[0].NodeID != node.ID || len(after[0].Containers) != 1 || after[0].Containers[0].ID != container.ID {
		t.Fatalf("revocation must retain only the node with an existing member container: %+v", after)
	}
	n := after[0]
	if n.InternalIP != "10.0.0.11" || n.KeyState != "failed" || n.KeyError != "key delivery failed" {
		t.Fatalf("revocation discarded node metadata: %+v", n)
	}
	if n.Allowed || n.State != "unallocated" || len(n.Candidates) != 0 || candidateCalls.Load() != 2 {
		t.Fatalf("revoked node still permits allocation or candidate queries: %+v", n)
	}
	// Resource responses do not query live inventory and must still omit
	// unauthorized nodes without a provisioning slot.
	response := selfCall(f, "GET", "/api/members/me/resources", resourceToken, nil)
	requireStatus(t, response, 200)
	var resources memberResourceView
	if err := json.Unmarshal(response.Body.Bytes(), &resources); err != nil {
		t.Fatal(err)
	}
	if len(resources.Nodes) != 0 {
		t.Fatal("resource response exposed unauthorized unallocated nodes", resources.Nodes)
	}
}

func TestPermissionDirectoryRejectsRegistryAndShowsRemovedWorker(t *testing.T) {
	f := setup(t)
	w, s := worker(t, strings.Repeat("a", 32), Inventory{}, nil)
	add(t, f, w, s, "permitted-worker")
	registryID := strings.Repeat("b", 32)
	if _, err := f.db.SQL.Exec("INSERT INTO cluster_nodes VALUES(?,?,?,'unused',0,'registry','')", registryID, "never-a-worker", "http://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	store := f.control.accounts.provision.runner.store
	if _, err := store.CreateInvitation("invalid", 1, "admin", members.NodePermissions{NodeIDs: []string{registryID}}); err == nil {
		t.Fatal("granted a registry as worker")
	}
	rows, err := store.Invitations()
	if err != nil || len(rows) != 0 {
		t.Fatal("failed grant persisted", rows, err)
	}
	if _, err = store.CreateInvitation("valid", 1, "admin", members.NodePermissions{NodeIDs: []string{w.ID}}); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		view := f.request(t, "GET", "/admin/member-invitations", nil)
		requireStatus(t, view, http.StatusOK)
		if !strings.Contains(view.Body.String(), want) || strings.Contains(view.Body.String(), w.Token) {
			t.Fatal("invalid invitation node list", want)
		}
	}
	check("permitted-worker")
	requireStatus(t, f.request(t, "DELETE", "/api/cluster/nodes/"+w.ID, nil), http.StatusOK)
	check("已移除节点")
	if _, err = store.CreateInvitation("stale", 1, "admin", members.NodePermissions{NodeIDs: []string{w.ID}}); err == nil {
		t.Fatal("removed worker granted by stale invitation view")
	}
}

func TestMetricsRequireCurrentGrantOrContainer(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	token := statusLogin(t, f, "alice", "Member-password-123")
	var metrics atomic.Int32
	module := moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		if r.URL.Path == "/api/gpu/overview" || r.URL.Path == "/api/member-disk" {
			metrics.Add(1)
		}
		return 200, map[string]bool{"ok": true}, nil
	})
	manual, server := worker(t, strings.Repeat("a", 32), Inventory{Containers: []Container{{ID: "manual", Owner: "alice"}}}, module)
	add(t, f, manual, server, "manual")
	other, otherServer := worker(t, strings.Repeat("b", 32), Inventory{Containers: []Container{{ID: "another", Owner: "bob"}}}, module)
	add(t, f, other, otherServer, "other")
	requireStatus(t, f.request(t, "PUT", "/api/members/"+id+"/node-permissions", members.NodePermissions{NodeIDs: []string{}}), 200)
	check := func(nodeID string, want int) {
		t.Helper()
		for _, resource := range []string{"gpu", "disk"} {
			requireStatus(t, selfCall(f, "GET", "/api/status/alice/"+resource+"?node_id="+nodeID, token, nil), want)
		}
	}
	check(manual.ID, 200)
	check(other.ID, 403)
	for _, state := range []string{"pending", "failed"} {
		if _, err := f.db.SQL.Exec("INSERT OR REPLACE INTO member_node_resources(member_id,node_id,state,updated_at) VALUES(?,?,?,?)", id, other.ID, state, platform.Now()); err != nil {
			t.Fatal(err)
		}
		status := selfCall(f, "GET", "/api/status/alice", token, nil)
		requireStatus(t, status, 200)
		if !strings.Contains(status.Body.String(), other.ID) {
			t.Fatal("historical allocation missing")
		}
		check(other.ID, 403)
	}
	if metrics.Load() != 2 {
		t.Fatal("unauthorized metrics request reached worker", metrics.Load())
	}
}

func TestDiskPollRechecksGrantAndOwnership(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	token := statusLogin(t, f, "alice", "Member-password-123")
	store := f.control.accounts.provision.runner.store
	var own atomic.Bool
	var reads atomic.Int32
	node := &Worker{
		ID: strings.Repeat("e", 32), Token: strings.Repeat("x", 32),
		Inventory: func(context.Context) (Inventory, error) {
			if own.Load() {
				return Inventory{Containers: []Container{{ID: "manual", Owner: "alice"}}}, nil
			}
			return Inventory{}, nil
		},
		Module: moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
			if r.URL.Path == "/api/member-disk" {
				reads.Add(1)
				if !own.Swap(false) {
					if err := store.SetNodePermissions(id, "admin", members.NodePermissions{NodeIDs: []string{}}); err != nil {
						t.Error(err)
					}
				}
			}
			return 200, map[string]string{"data": "private-result"}, nil
		}),
	}
	server := httptest.NewServer(node)
	defer server.Close()
	add(t, f, node, server, "poll")
	for _, owned := range []bool{false, true} {
		own.Store(owned)
		w := selfCall(f, "GET", "/api/status/alice/disk?node_id="+node.ID+"&after=1&session=current&usage=1", token, nil)
		requireStatus(t, w, 403)
		if strings.Contains(w.Body.String(), "private-result") {
			t.Fatal("returned stale metrics")
		}
	}
	if reads.Load() != 2 {
		t.Fatal("poll must reach worker before revocation")
	}
}
