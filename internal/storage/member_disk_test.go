package storage

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func TestMemberOnlineDirectoryOwnership(t *testing.T) {
	p, d := workspacePlatform(t)
	user := platform.User{Role: "viewer", Username: "member:alice"}
	call := func(query string, want int) object {
		t.Helper()
		status, data, err := p.api.memberDisk(httptest.NewRequest("GET", "/api/member-disk"+query, nil), user)
		if e, ok := err.(*httpapi.Error); ok {
			status = e.Status
		}
		if status != want {
			t.Fatalf("%s: %v %v", query, status, err)
		}
		if data == nil {
			return nil
		}
		return data.(object)
	}
	call("", 200)
	if d.starts != 0 {
		t.Fatal("unassigned member opened node workspace")
	}
	if err := p.db.setOwner(d.ids[0], "alice", "admin"); err != nil {
		t.Fatal(err)
	}
	response := call("", 200)
	raw := httpapi.JSONText(response)
	if strings.Contains(raw, d.ids[1]) || strings.Contains(raw, "alias") || strings.Contains(raw, "train") || !strings.Contains(raw, "alice") {
		t.Fatal("workspace leaked or missing", raw)
	}
	query := "?session=" + d.id + "&container="
	call(query+d.ids[1], 403)
	mine := query + d.ids[0]
	call(mine+"&source=1", 200)
	for _, invalid := range []string{"&source=-1", "&source=0&source=1", "&path=../etc", "&usage_only=true&refresh_usage=true", "&owner=bob", "&action=sync"} {
		call(mine+invalid, 400)
	}
	if err := p.db.setOwner(d.ids[0], "bob", "admin"); err != nil {
		t.Fatal(err)
	}
	call(mine+"&after=previous", 403)
	call(mine, 403)
}

func TestRetiredStorageRoutes(t *testing.T) {
	p := newTestPlatform(t)
	p.Login(true, "admin", "A-test-password-123")
	for _, path := range []string{"/api/jobs", "/api/jobs/" + strings.Repeat("a", 32) + "/view", "/api/settings"} {
		p.Expect(404, "GET", path, nil, nil)
	}
	state := p.Expect(200, "GET", "/api/state", nil, nil)
	if state["filesystems"] == nil || len(state) != 2 {
		t.Fatal(state)
	}
}

func TestMemberDirectoryRevocationBeforeReply(t *testing.T) {
	p, d := workspacePlatform(t)
	if err := p.db.setOwner(d.ids[0], "alice", "admin"); err != nil {
		t.Fatal(err)
	}
	p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	p.api.workspaceNode.run = func(ctx context.Context, args []string, timeout int) (string, error) {
		if args[2] == "exec" {
			if err := p.db.setOwner(d.ids[0], "bob", "admin"); err != nil {
				t.Fatal(err)
			}
		}
		return d.run(ctx, args, timeout)
	}
	user := platform.User{Role: "viewer", Username: "member:alice"}
	_, v, err := p.api.memberDisk(httptest.NewRequest("GET", httpapi.MemberDiskPath+"?session="+d.id+"&container="+d.ids[0], nil), user)
	if e, ok := err.(*httpapi.Error); !ok || e.Status != 403 || v != nil {
		t.Fatalf("returned a revoked page: %v %v", v, err)
	}
}
