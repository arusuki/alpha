package cluster

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"project-alpha/internal/members"
	"project-alpha/internal/platform"
)

func TestMemberDiskProxyAccessBoundary(t *testing.T) {
	f := setup(t)
	id, resourceToken := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	token := statusLogin(t, f, "alice", "Member-password-123")
	path := "/api/status/alice/disk"
	for _, credential := range []string{"", resourceToken} {
		requireStatus(t, selfCall(f, "GET", path, credential, nil), 401)
	}
	requireStatus(t, selfCall(f, "GET", "/api/status/bob/disk", token, nil), 403)
	requireStatus(t, selfCall(f, "POST", path, token, nil), 404)
	requireStatus(t, selfCall(f, "GET", path+"/extra", token, nil), 404)
	for _, route := range []string{"/api/member-disk", "/api/state", "/api/cluster/nodes/" + strings.Repeat("1", 32) + "/api/member-disk"} {
		requireStatus(t, selfCall(f, "GET", route, token, nil), 401)
	}
	calls := 0
	w, server := worker(t, strings.Repeat("1", 32), Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
		calls++
		if r.Method != "GET" || r.URL.RequestURI() != "/api/member-disk?container=mine&offset=100&path=data&refresh=true&session=current&source=1" || user.ID != id || user.Username != "member:alice" || user.Role != "viewer" {
			t.Errorf("unexpected member disk request: %s %+v", r.URL, user)
		}
		return 200, map[string]any{"entries": []any{}}, nil
	}))
	add(t, f, w, server, "Disk node")
	query := "?node_id=" + w.ID + "&container=mine&path=data&offset=100&session=current&source=1&refresh=true"
	requireStatus(t, selfCall(f, "GET", path+query, token, nil), 200)
	for _, bad := range []string{"", "?node_id=bad", query + "&node_id=" + w.ID, query + "&owner=bob", query + "&hours=72", query + "&url=http://other", query + "&%ZZ=1"} {
		requireStatus(t, selfCall(f, "GET", path+bad, token, nil), 400)
	}
	requireStatus(t, selfCall(f, "GET", path+"?node_id="+strings.Repeat("f", 32), token, nil), 404)
	if calls != 1 {
		t.Fatal("invalid requests reached worker", calls)
	}
	server.Close()
	requireStatus(t, selfCall(f, "GET", path+query, token, nil), 502)
	requireStatus(t, selfCall(f, "POST", "/api/status/alice/logout", token, nil), 200)
	requireStatus(t, selfCall(f, "GET", path+query, token, nil), 401)
}

func TestDiskPollRechecksSessionWithoutManagementWrites(t *testing.T) {
	f := setup(t)
	id, _ := registerResource(t, f, "alice")
	awaitIdle(t, f, id)
	token := statusLogin(t, f, "alice", "Member-password-123")
	var writes atomic.Int32
	w := &Worker{ID: strings.Repeat("d", 32), Token: strings.Repeat("secret", 8), Module: moduleFunc(func(_ http.ResponseWriter, _ *http.Request, _ platform.User) (int, any, error) {
		if err := (&members.Store{Database: f.db}).Logout(token); err != nil {
			t.Error(err)
		}
		return 200, map[string]string{"private": "revoked"}, nil
	})}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			writes.Add(1)
		}
		w.ServeHTTP(rw, r)
	}))
	defer server.Close()
	add(t, f, w, server, "poll")
	writes.Store(0)
	result := selfCall(f, "GET", "/api/status/alice/disk?node_id="+w.ID+"&session=session&usage=1&after=1", token, nil)
	if writes.Load() != 0 {
		t.Error("member read triggered management request")
	}
	requireStatus(t, result, 401)
}
