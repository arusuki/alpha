package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
	"project-alpha/internal/registry"
)

const resourceTestKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"

func selfCall(f *fixture, method, path, token string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	return w
}

func registerResource(t *testing.T, f *fixture, name string) (string, string) {
	t.Helper()
	store := &members.Store{Database: f.db}
	invite, e := store.CreateInvitation("resources", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
	if e != nil {
		t.Fatal(e)
	}
	choices := registrationChoices(t, f)
	w := selfCall(f, "POST", "/api/members/register", "", map[string]any{"containers": choices, "username": name, "ssh_public_key": resourceTestKey, "password": "Member-password-123", "invitation_code": invite.Code, "schema_revision": 1, "profile": map[string]string{}})
	requireStatus(t, w, 201)
	var v struct {
		ID    string `json:"id"`
		Token string `json:"resource_token"`
	}
	if e = json.Unmarshal(w.Body.Bytes(), &v); e != nil {
		t.Fatal(e)
	}
	if len(v.Token) != 64 {
		t.Fatal("no member token")
	}
	return v.ID, v.Token
}

func awaitResource(t *testing.T, f *fixture, id, node, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var s string
		e := f.db.SQL.QueryRow("SELECT state FROM member_node_resources WHERE member_id=? AND node_id=?", id, node).Scan(&s)
		if e == nil && s == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("member %s node %s never became %s", id, node, want)
}

func awaitIdle(t *testing.T, f *fixture, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending int
		e := f.db.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending)
		if e == nil && pending == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("member queue never idle")
}

func TestMemberSelfServiceRetryIsolationAndUnassign(t *testing.T) {
	f := setup(t)
	var mu sync.Mutex
	fail := true
	deleteFail := false
	created := map[string]int{}
	module := moduleFunc(func(_ http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
		mu.Lock()
		defer mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/api/containers/members/")
		if !identifier.MatchString(id) {
			return 404, nil, nil
		}
		var req map[string]string
		json.NewDecoder(r.Body).Decode(&req)
		if req["ssh_public_key"] != resourceTestKey || u.ID != id {
			t.Errorf("wrong user/key %v %+v", req, u)
		}
		if r.Method == "DELETE" {
			if deleteFail {
				return 0, nil, httpapi.NewError(503, "offline")
			}
			return 200, map[string]bool{"ok": true}, nil
		}
		if fail {
			return 0, nil, httpapi.NewError(409, "node unavailable")
		}
		created[id]++
		return 200, map[string]any{"id": strings.Repeat("a", 64), "name": "alpha-" + id, "port": 2222, "ssh_host": "node.test"}, nil
	})
	nodeID := strings.Repeat("1", 32)
	w, s := worker(t, nodeID, Inventory{}, module)
	add(t, f, w, s, "Node")
	alice, token := registerResource(t, f, "alice")
	awaitResource(t, f, alice, nodeID, "failed")
	awaitIdle(t, f, alice)
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", "invalid", nil), 401)
	response := selfCall(f, "GET", "/api/members/me/resources", token, nil)
	requireStatus(t, response, 200)
	if strings.Contains(response.Body.String(), w.Token) || strings.Contains(response.Body.String(), token) {
		t.Fatal("secret leak")
	}
	requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, map[string]string{"node_id": nodeID, "username": "someone_else"}), 400)
	mu.Lock()
	fail = false
	mu.Unlock()
	requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, map[string]string{"node_id": nodeID, "mode": "create"}), 200)
	awaitResource(t, f, alice, nodeID, "ready")
	awaitIdle(t, f, alice)
	var requests sync.WaitGroup
	for range 12 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			response := selfCall(f, "POST", "/api/members/me/containers", token, map[string]string{"node_id": nodeID, "mode": "create"})
			if response.Code != 200 && response.Code != 409 {
				t.Errorf("retry status %d: %s", response.Code, response.Body.String())
			}
		}()
	}
	requests.Wait()
	awaitIdle(t, f, alice)
	mu.Lock()
	if created[alice] != 1 {
		t.Fatal("duplicate container")
	}
	mu.Unlock()
	bob, bobToken := registerResource(t, f, "bob")
	awaitResource(t, f, bob, nodeID, "ready")
	awaitIdle(t, f, bob)
	response = selfCall(f, "GET", "/api/members/me/resources", bobToken, nil)
	requireStatus(t, response, 200)
	if strings.Contains(response.Body.String(), alice) {
		t.Fatal("cross-member resources leaked")
	}
	// This fixture has no access pool. Mark the zero-side-effect access entries
	// deleted so the test focuses on node cleanup and durable deletion failures.
	if _, e := f.db.SQL.Exec("UPDATE member_access SET invite_state='deleted',key_state='deleted' WHERE member_id=?", alice); e != nil {
		t.Fatal(e)
	}
	mu.Lock()
	deleteFail = true
	mu.Unlock()
	requireStatus(t, f.request(t, "DELETE", "/api/members/"+alice, map[string]string{}), 409)
	awaitResource(t, f, alice, nodeID, "failed")
	awaitIdle(t, f, alice)
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", token, nil), 401)
	requireStatus(t, f.request(t, "DELETE", "/api/cluster/nodes/"+nodeID, map[string]string{}), 409)
	mu.Lock()
	deleteFail = false
	mu.Unlock()
	requireStatus(t, f.request(t, "DELETE", "/api/members/"+alice, map[string]string{}), 200)
	for _, table := range []string{"members", "member_access", "member_node_resources", "member_work"} {
		column := "member_id"
		if table == "members" {
			column = "id"
		}
		var count int
		if err := f.db.SQL.QueryRow("SELECT count(*) FROM "+table+" WHERE "+column+"=?", alice).Scan(&count); err != nil || count != 0 {
			t.Fatalf("successful delete retained %s: %d %v", table, count, err)
		}
	}
	requireStatus(t, f.request(t, "GET", "/api/members/"+alice+"/resources", nil), 404)
	if err := f.control.accounts.provision.runner.provisionMember(context.Background(), alice); err != nil {
		t.Fatalf("stale queue entry failed after deletion: %v", err)
	}
	response = selfCall(f, "GET", "/api/members/me/resources", bobToken, nil)
	requireStatus(t, response, 200)
}

func TestRegistrationReservesResourcesAtomically(t *testing.T) {
	f := setup(t)
	if _, e := f.db.SQL.Exec(`CREATE TRIGGER fail_member_resources BEFORE INSERT ON member_work BEGIN SELECT RAISE(ABORT,'queue unavailable'); END`); e != nil {
		t.Fatal(e)
	}
	store := &members.Store{Database: f.db}
	i, e := store.CreateInvitation("atomic", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
	if e != nil {
		t.Fatal(e)
	}
	_, e = store.RegisterWith(members.Registration{Containers: registrationChoices(t, f), Password: "Member-password-123", Username: "alice", SSHKey: resourceTestKey, InvitationCode: i.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}}, f.control.accounts.provision.runner.reserveRegistration)
	if e == nil {
		t.Fatal("expected failure")
	}
	for _, table := range []string{"members", "member_access", "member_work"} {
		var count int
		if e = f.db.SQL.QueryRow("SELECT count(*) FROM " + table).Scan(&count); e != nil || count != 0 {
			t.Fatalf("partial %s %d %v", table, count, e)
		}
	}
	var used int
	f.db.SQL.QueryRow("SELECT used FROM member_invitations WHERE id=?", i.ID).Scan(&used)
	if used != 0 {
		t.Fatal("quota consumed")
	}
}

func TestMemberDeletionIncludesWorkersWithoutProvisioningSlots(t *testing.T) {
	f := setup(t)
	id, token := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	if _, err := f.db.SQL.Exec("UPDATE member_access SET invite_state='deleted',key_state='deleted' WHERE member_id=?", id); err != nil {
		t.Fatal(err)
	}
	deleted := false
	module := moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		if r.Method != "DELETE" || r.URL.Path != "/api/containers/members/"+id {
			t.Fatalf("unexpected node request: %s %s", r.Method, r.URL.Path)
		}
		deleted = true
		return 200, map[string]bool{"ok": true}, nil
	})
	node, server := worker(t, strings.Repeat("9", 32), Inventory{}, module)
	add(t, f, node, server, "new worker")
	awaitIdle(t, f, id)
	requireStatus(t, f.request(t, "DELETE", "/api/members/"+id, map[string]string{}), 200)
	if !deleted {
		t.Fatal("worker with manually assigned containers was skipped")
	}
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", token, nil), 401)
}

func TestInterruptedQueueRestartsWithoutDuplicatingNodeSlots(t *testing.T) {
	f := setup(t)
	f.control.accounts.provision.stopProvision()
	// An interrupted pending item must survive close/reopen. No external resources
	// are needed to verify that failures become explicit and the unique slot stays.
	store := &members.Store{Database: f.db}
	invite, _ := store.CreateInvitation("restart", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
	m, e := store.RegisterWith(members.Registration{Containers: registrationChoices(t, f), Password: "Member-password-123", Username: "alice", SSHKey: resourceTestKey, InvitationCode: invite.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}}, f.control.accounts.provision.runner.reserveRegistration)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.db.SQL.Exec("UPDATE member_access SET invite_state='creating' WHERE member_id=?", m.ID); e != nil {
		t.Fatal(e)
	}
	f.control.Close()
	next, e := NewControl(f.db)
	if e != nil {
		t.Fatal(e)
	}
	defer next.Close()
	f.control = next
	awaitIdle(t, f, m.ID)
	a, e := next.accounts.provision.runner.bastion.Access(m.ID)
	if e != nil || a.InviteState != "unknown" {
		t.Fatalf("%+v %v", a, e)
	}
	var count int
	if e = f.db.SQL.QueryRow("SELECT count(*) FROM member_work WHERE member_id=?", m.ID).Scan(&count); e != nil || count != 1 {
		t.Fatal(fmt.Sprint(count, e))
	}
}

func TestMemberTokenRotationAndCrossSiteGuards(t *testing.T) {
	f := setup(t)
	id, token := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	requireStatus(t, selfCall(f, "POST", "/api/members/me/token", token, map[string]string{}), 404)
	requireStatus(t, selfCall(f, "POST", "/api/members/"+id+"/token", token, map[string]string{}), 401)
	response := f.request(t, "POST", "/api/members/"+id+"/token", map[string]string{})
	requireStatus(t, response, 200)
	var v map[string]string
	json.Unmarshal(response.Body.Bytes(), &v)
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", token, nil), 401)
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", v["resource_token"], nil), 200)
	r := httptest.NewRequest("POST", "http://127.0.0.1/api/members/me/retry", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+v["resource_token"])
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://evil.test")
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, r)
	requireStatus(t, w, 403)
}

func registrationChoices(t *testing.T, f *fixture) []members.ContainerChoice {
	t.Helper()
	nodes, err := f.control.catalog.List("worker")
	if err != nil {
		t.Fatal(err)
	}
	out := []members.ContainerChoice{}
	for _, n := range nodes {
		out = append(out, members.ContainerChoice{NodeID: n.ID, Mode: "create"})
	}
	return out
}

func TestRestartRequeuesInterruptedMemberWorkAtomically(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	f.control.accounts.provision.stopProvision()
	f.insertNode(t, Node{ID: "node", Name: "node", URL: "http://localhost", Token: strings.Repeat("w", 64), Kind: "worker", InternalIP: "10.0.0.1"})
	if _, err := f.db.SQL.Exec("INSERT INTO member_node_resources(member_id,node_id,state,updated_at) VALUES(?,'node','running',0); UPDATE member_access SET invite_state='creating'; CREATE TRIGGER stop_queue BEFORE UPDATE ON member_work BEGIN SELECT RAISE(ABORT,'interrupted'); END", id); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(resumeProvision); err == nil {
		t.Fatal("failed queue write accepted")
	}
	a, err := f.control.accounts.provision.runner.bastion.Access(id)
	if err != nil || a.InviteState != "creating" {
		t.Fatal("partial recovery", a, err)
	}
	if _, err = f.db.SQL.Exec("DROP TRIGGER stop_queue"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = f.db.Transaction(resumeProvision); err != nil {
			t.Fatal(err)
		}
	}
	var pending int
	if err = f.db.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending); err != nil || pending != 1 {
		t.Fatal(pending, err)
	}
	a, err = f.control.accounts.provision.runner.bastion.Access(id)
	if err != nil || a.InviteState != "unknown" {
		t.Fatal(a, err)
	}
	requireStatus(t, f.request(t, "POST", "/api/members/"+id+"/retry", map[string]string{}), 503)
}

func TestSharedRegistrationWriter(t *testing.T) {
	f := setup(t)
	store := members.Store{Database: f.db}
	invite, err := store.CreateInvitation("queue", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	req := members.Registration{Password: "Member-password-123", Username: "alice", SSHKey: resourceTestKey, InvitationCode: invite.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}}
	token := platform.RandomHex(32)
	register := func(ctx context.Context) (members.Member, error) {
		return f.control.accounts.Members.RegisterRegistry(ctx, req, token)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := register(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var used int
	if err := f.db.SQL.QueryRow("SELECT used FROM member_invitations WHERE id=?", invite.ID).Scan(&used); err != nil || used != 0 {
		t.Fatal("canceled registration consumed quota", used, err)
	}
	var ids [3]string
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			m, err := register(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = m.ID
		})
	}
	wg.Wait()
	if ids[0] == "" || ids[0] != ids[1] || ids[0] != ids[2] {
		t.Fatal("duplicate registration", ids)
	}
	awaitIdle(t, f, ids[0])
	var access, work int
	if err := f.db.SQL.QueryRow("SELECT (SELECT used FROM member_invitations WHERE id=?),(SELECT count(*) FROM member_access WHERE member_id=?),(SELECT count(*) FROM member_work WHERE member_id=?)", invite.ID, ids[0], ids[0]).Scan(&used, &access, &work); err != nil || used != 1 || access != 1 || work != 1 {
		t.Fatal(used, access, work, err)
	}
	f.control.Close()
	var api *httpapi.Error
	if _, err := register(t.Context()); !errors.As(err, &api) || api.Status != 503 {
		t.Fatal("registration after shutdown", err)
	}
}

func TestBackgroundRetryIsolatesMembers(t *testing.T) {
	f := setup(t)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var aliceCalls atomic.Int32
	w, s := worker(t, strings.Repeat("a", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
		if u.Username == "member:alice" {
			switch aliceCalls.Add(1) {
			case 1:
				return 0, nil, httpapi.NewError(409, "worker unavailable")
			case 2:
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return 0, nil, r.Context().Err()
				}
			default:
				t.Error("duplicate retry")
			}
		}
		return 200, map[string]any{"id": strings.Repeat("c", 64), "name": "workspace", "port": 2222}, nil
	}))
	add(t, f, w, s, "node")
	id, token := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	awaitResource(t, f, id, w.ID, "failed")
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- selfCall(f, "POST", "/api/members/me/retry", token, map[string]string{}) }()
	select {
	case response := <-result:
		requireStatus(t, response, 202)
	case <-time.After(5 * time.Second):
		t.Fatal("retry waited for worker")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker not called")
	}
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", token, nil), 200)
	requireStatus(t, selfCall(f, "POST", "/api/members/me/retry", token, map[string]string{}), 409)
	var conflict *httpapi.Error
	if _, err := f.control.RegistryDispatch(t.Context(), registry.Request{Action: "retry", Token: token}); !errors.As(err, &conflict) || conflict.Status != 409 {
		t.Fatal("registry bypassed active member", err)
	}
	f.control.accounts.provision.wakeProvision()
	requireStatus(t, f.request(t, "DELETE", "/api/members/"+id, map[string]string{}), 409)
	requireStatus(t, f.request(t, "PUT", "/api/members/"+id+"/node-permissions", members.NodePermissions{NodeIDs: []string{}}), 409)
	bob, _ := registerResource(t, f, "bob")
	awaitResource(t, f, bob, w.ID, "ready")
	unblock()
	awaitIdle(t, f, id)
	awaitResource(t, f, id, w.ID, "ready")
	if aliceCalls.Load() != 2 {
		t.Fatal(aliceCalls.Load())
	}
}

func TestAssignmentPreservesQueuedKeyDelivery(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	var puts, patches atomic.Int32
	w, s := worker(t, strings.Repeat("b", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		switch r.Method {
		case "PUT":
			puts.Add(1)
			return 200, map[string]any{"id": strings.Repeat("b", 64), "name": "ready", "port": 2222}, nil
		case "PATCH":
			patches.Add(1)
			return 200, map[string]bool{"ok": true}, nil
		}
		return 404, nil, nil
	}))
	add(t, f, w, s, "node")
	ctx, err := f.control.accounts.provision.beginMember(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer f.control.accounts.provision.endMember(id)
		if _, err := f.db.SQL.Exec("INSERT INTO member_key_sync VALUES(?,?,'pending',''); UPDATE member_work SET pending=1 WHERE member_id=?", id, w.ID, id); err != nil {
			t.Fatal(err)
		}
		if err := f.control.accounts.provision.assignContainer(ctx, id, id, containerApplication{ContainerChoice: members.ContainerChoice{NodeID: w.ID, Mode: "create"}}); err != nil {
			t.Fatal(err)
		}
		var pending bool
		if err := f.db.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending); err != nil || !pending || patches.Load() != 0 {
			t.Fatal("assignment consumed pending work", pending, err)
		}
	}()
	f.control.accounts.provision.wakeProvision()
	awaitIdle(t, f, id)
	if puts.Load() != 1 || patches.Load() != 1 {
		t.Fatal(puts.Load(), patches.Load())
	}
}

func TestInterruptedMemberRequestResumesOnRestart(t *testing.T) {
	for _, method := range []string{"PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			f := setup(t)
			id, token := registerResource(t, f, "alice")
			awaitIdle(t, f, id)
			if method == "DELETE" {
				if _, err := f.db.SQL.Exec("UPDATE member_access SET invite_state='deleted',key_state='deleted' WHERE member_id=?", id); err != nil {
					t.Fatal(err)
				}
			}
			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			var calls atomic.Int32
			w, s := worker(t, strings.Repeat("c", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
				if u.ID != id || r.Method != method {
					t.Errorf("wrong replay %s %s", u.ID, r.Method)
				}
				var req map[string]string
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				if method == "PUT" && req["mode"] != "create" {
					t.Error("lost original choice")
				}
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return 0, nil, httpapi.NewError(503, "interrupted")
				}
				return 200, map[string]any{"ok": true, "id": strings.Repeat("c", 64), "name": "recovered", "port": 2222}, nil
			}))
			add(t, f, w, s, "node")
			response := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				if method == "DELETE" {
					response <- f.request(t, "DELETE", "/api/members/"+id, map[string]string{})
					return
				}
				response <- selfCall(f, "POST", "/api/members/me/containers", token, map[string]string{"mode": "create", "node_id": w.ID})
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("worker not reached")
			}
			select {
			case <-response:
				t.Fatal("success reported before worker returned")
			default:
			}
			requireStatus(t, f.request(t, "POST", "/api/members/"+id+"/token", map[string]string{}), 409)
			stopped := make(chan struct{})
			go func() {
				f.control.Close()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown did not cancel active request")
			}
			select {
			case r := <-response:
				if r.Code == 200 {
					t.Fatal("interrupted operation reported success")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("request not released")
			}
			want := "running"
			if method == "DELETE" {
				want = "deleting"
			}
			awaitResource(t, f, id, w.ID, want)
			var pending bool
			if err := f.db.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending); err != nil || !pending {
				t.Fatal(pending, err)
			}
			requireStatus(t, f.request(t, "POST", "/api/members/"+id+"/token", map[string]string{}), 503)
			next, err := NewControl(f.db)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			if method == "PUT" {
				awaitResource(t, f, id, w.ID, "ready")
				awaitIdle(t, f, id)
			} else {
				deadline := time.Now().Add(5 * time.Second)
				for {
					var count int
					if err := f.db.SQL.QueryRow("SELECT count(*) FROM members WHERE id=?", id).Scan(&count); err != nil {
						t.Fatal(err)
					}
					if count == 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("deletion did not finish")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if calls.Load() != 2 {
				t.Fatal("unexpected worker calls", calls.Load())
			}
		})
	}
}

func TestAssignmentWriteFailureKeepsWorkRecoverable(t *testing.T) {
	f := setup(t)
	id, token := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	var calls atomic.Int32
	w, s := worker(t, strings.Repeat("d", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		calls.Add(1)
		return 200, map[string]any{"id": strings.Repeat("d", 64), "name": "one", "port": 2222}, nil
	}))
	add(t, f, w, s, "node")
	if _, err := f.db.SQL.Exec("CREATE TRIGGER fail_ready BEFORE UPDATE ON member_node_resources WHEN NEW.state='ready' BEGIN SELECT RAISE(ABORT,'lost result'); END"); err != nil {
		t.Fatal(err)
	}
	body := map[string]string{"mode": "create", "node_id": w.ID}
	requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, body), 500)
	var pending bool
	if err := f.db.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending); err != nil || !pending {
		t.Fatal("lost interrupted work", pending, err)
	}
	if _, err := f.db.SQL.Exec("DROP TRIGGER fail_ready"); err != nil {
		t.Fatal(err)
	}
	f.control.accounts.provision.wakeProvision()
	awaitIdle(t, f, id)
	awaitResource(t, f, id, w.ID, "ready")
	before := calls.Load()
	requireStatus(t, selfCall(f, "POST", "/api/members/me/containers", token, body), 200)
	if before < 2 || before != calls.Load() {
		t.Fatal("recreated a completed allocation", before, calls.Load())
	}
}

func TestBusyWorkerKeepsAllocationQueued(t *testing.T) {
	f := setup(t)
	var busy atomic.Bool
	busy.Store(true)
	seen := make(chan struct{}, 1)
	w, s := worker(t, strings.Repeat("e", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, _ *http.Request, _ platform.User) (int, any, error) {
		if busy.Load() {
			select {
			case seen <- struct{}{}:
			default:
			}
			return 0, nil, httpapi.NewError(http.StatusLocked, "worker busy")
		}
		return 200, map[string]any{"id": strings.Repeat("a", 64), "name": "workspace", "port": 2222}, nil
	}))
	add(t, f, w, s, "worker")
	id, _ := registerResource(t, f, "alice")
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Fatal("no attempt")
	}
	busy.Store(false)
	f.control.accounts.provision.wakeProvision()
	awaitResource(t, f, id, w.ID, "ready")
	awaitIdle(t, f, id)
}

func TestDeleteRollbackRemainsQueued(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	if _, err := f.db.SQL.Exec("CREATE TRIGGER fail_delete BEFORE DELETE ON members BEGIN SELECT RAISE(ABORT,'lost delete'); END"); err != nil {
		t.Fatal(err)
	}
	response := f.request(t, "DELETE", "/api/members/"+id, map[string]string{})
	requireStatus(t, response, 409)
	if !strings.Contains(response.Body.String(), "lost delete") {
		t.Fatal(response.Body.String())
	}
	f.control.Close()
	var pending bool
	if err := f.db.SQL.QueryRow("SELECT pending FROM member_work WHERE member_id=?", id).Scan(&pending); err != nil || !pending {
		t.Fatal("lost deletion", pending, err)
	}
	if _, err := f.db.SQL.Exec("DROP TRIGGER fail_delete"); err != nil {
		t.Fatal(err)
	}
	control, err := NewControl(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var count int
		if err := f.db.SQL.QueryRow("SELECT count(*) FROM members WHERE id=?", id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("restart did not finish deletion")
}

func TestSlowBackgroundReconcileDoesNotBlockMemberRequests(t *testing.T) {
	f := setup(t)
	id, token := registerResource(t, f, "interactive")
	awaitIdle(t, f, id)
	login := statusLogin(t, f, "interactive", "Member-password-123")
	started := make(chan string, reconcileLimit)
	release := make(chan struct{})
	defer close(release)
	w, s := worker(t, strings.Repeat("a", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
		if r.Method == "PUT" && strings.HasPrefix(u.Username, "member:slow") {
			started <- u.ID
			select {
			case <-release:
			case <-r.Context().Done():
				return 0, nil, r.Context().Err()
			}
		}
		return 200, map[string]any{"ok": true, "id": strings.Repeat("e", 64), "name": "ready", "port": 2222}, nil
	}))
	add(t, f, w, s, "worker")
	for i := range reconcileLimit {
		registerResource(t, f, fmt.Sprintf("slow%d", i))
	}
	blocked := map[string]bool{}
	for range reconcileLimit {
		select {
		case member := <-started:
			blocked[member] = true
		case <-time.After(5 * time.Second):
			t.Fatal("background work did not saturate", len(blocked))
		}
	}
	if len(blocked) != reconcileLimit {
		t.Fatal("a member was scheduled twice", blocked)
	}
	post := func(path, token string, body any, status int) {
		t.Helper()
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- selfCall(f, "POST", path, token, body) }()
		select {
		case response := <-result:
			requireStatus(t, response, status)
		case <-time.After(5 * time.Second):
			t.Fatal("request waited for unrelated background work", path)
		}
	}
	invite, err := f.control.accounts.provision.runner.store.CreateInvitation("fresh", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	post("/api/members/register", "", map[string]any{"containers": registrationChoices(t, f), "username": "fresh", "ssh_public_key": resourceTestKey, "password": "Member-password-123", "invitation_code": invite.Code, "schema_revision": 1, "profile": map[string]string{}}, 201)
	post("/api/members/me/retry", token, struct{}{}, 202)
	post("/api/status/interactive/keys", login, map[string]string{"ssh_public_key": secondMemberKey}, 202)
	post("/api/members/me/containers", token, map[string]string{"mode": "create", "node_id": w.ID}, 200)
	awaitResource(t, f, id, w.ID, "ready")
}

func TestMemberCommandsRequireEmptyObject(t *testing.T) {
	f := setup(t)
	id, token := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	payload := map[string]string{"mode": "create"}
	requireStatus(t, selfCall(f, "POST", "/api/members/me/retry", token, payload), 400)
	for _, suffix := range []string{"/token", "/retry"} {
		requireStatus(t, f.request(t, "POST", "/api/members/"+id+suffix, payload), 400)
	}
	requireStatus(t, f.request(t, "DELETE", "/api/members/"+id, payload), 400)
	requireStatus(t, selfCall(f, "GET", "/api/members/me/resources", token, nil), 200)
}

func TestAssignmentReservationRollbackDoesNotPublish(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	w, s := worker(t, strings.Repeat("b", 32), Inventory{}, nil)
	add(t, f, w, s, "worker")
	if _, err := f.db.SQL.Exec(`CREATE TRIGGER reject_assignment BEFORE INSERT ON audit WHEN NEW.action='member.container.request' BEGIN SELECT RAISE(ABORT,'audit failed'); END`); err != nil {
		t.Fatal(err)
	}
	cmd := &memberCommand{action: reserveContainer, id: id, actor: id, choice: containerApplication{ContainerChoice: members.ContainerChoice{Mode: "create", NodeID: w.ID}}}
	err := f.control.accounts.provision.commands.submit(t.Context(), cmd)
	if err == nil || !strings.Contains(err.Error(), "audit failed") || cmd.assignment != (memberAssignment{}) {
		t.Fatalf("published rolled-back assignment: %+v %v", cmd.assignment, err)
	}
	var count int
	if err := f.db.SQL.QueryRow("SELECT count(*) FROM member_node_resources WHERE member_id=?", id).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
