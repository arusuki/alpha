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
	call := func(query string, want int) any {
		t.Helper()
		status, data, err := p.api.memberDisk(httptest.NewRequest("GET", "/api/member-disk"+query, nil), user)
		if e, ok := err.(*httpapi.Error); ok {
			status = e.Status
		}
		if status != want {
			t.Fatalf("%s: %v %v", query, status, err)
		}
		return data
	}
	unassigned := call("", 200).(object)
	if d.starts != 0 || unassigned["filesystems"] == nil || unassigned["session"] != nil {
		t.Fatal("unassigned member opened node workspace")
	}
	p.Expect(200, "PUT", httpapi.OwnersPath, object{"container_id": d.ids[0], "owner": "alice"}, nil)
	for _, invalid := range []object{
		{"container_id": d.ids[0]},
		{"container_id": d.ids[0], "owner": nil},
		{"container_id": d.ids[0], "owner": "", "snapshot_id": "old"},
		{"container_id": d.ids[0], "Owner": "bob"},
	} {
		p.Expect(400, "PUT", httpapi.OwnersPath, invalid, nil)
	}
	response := call("", 200).(object)
	if response["usage"] == nil || response["filesystems"] != nil {
		t.Fatal("expected one capacity source", response)
	}
	raw := httpapi.JSONText(response)
	if strings.Contains(raw, d.ids[1]) || strings.Contains(raw, "alias") || strings.Contains(raw, "train") || !strings.Contains(raw, "alice") {
		t.Fatal("workspace leaked or missing", raw)
	}
	query := "?session=" + d.id + "&container="
	call(query+d.ids[1], 403)
	mine := query + d.ids[0]
	call(mine+"&source=1", 200)
	call(mine+"&source=1&refresh=true", 200)
	before := d.started[d.ids[0]]
	d.started[d.ids[0]] = "replaced"
	call("", 409)
	call("?session="+d.id+"&usage=1", 409)
	call(mine, 409)
	call(mine+"&after=old", 409)
	d.started[d.ids[0]] = before
	call("?session="+d.id+"&usage=1", 200)
	for _, invalid := range []string{"&refresh=invalid", "&refresh=true&expand=true", "&refresh=true&after=old", "&source=-1", "&source=0&source=1", "&path=../etc", "&usage_only=true&refresh_usage=true", "&owner=bob", "&action=sync"} {
		call(mine+invalid, 400)
	}
	p.Expect(200, "PUT", httpapi.OwnersPath, object{"container_id": d.ids[0], "owner": "bob"}, nil)
	call(mine+"&after=previous", 403)
	call(mine, 403)
}

func TestMemberDiskRevokedDuringRead(t *testing.T) {
	for _, action := range []string{"open", "list"} {
		t.Run(action, func(t *testing.T) {
			p, d := workspacePlatform(t)
			user := platform.User{Role: "viewer", Username: "member:alice"}
			id := d.ids[0]
			p.Expect(200, "PUT", httpapi.OwnersPath, object{"container_id": id, "owner": "alice"}, nil)
			query := ""
			if action == "list" {
				if _, _, err := p.api.manageWorkspace(t.Context(), "admin", workspaceRequest{Action: "open"}); err != nil {
					t.Fatal(err)
				}
				query = "?container=" + id + "&session=" + d.id
			}
			p.api.workspaceNode.run = func(ctx context.Context, args []string, timeout int) (string, error) {
				if args[2] == "run" || args[2] == "exec" {
					p.Expect(200, "PUT", httpapi.OwnersPath, object{"container_id": id, "owner": "bob"}, nil)
				}
				return d.run(ctx, args, timeout)
			}
			_, data, err := p.api.memberDisk(httptest.NewRequest("GET", "/api/member-disk"+query, nil), user)
			if e, ok := err.(*httpapi.Error); !ok || e.Status != 403 || data != nil {
				t.Fatalf("released revoked data: %v %v", data, err)
			}
		})
	}
}

func TestRetiredStorageRoutes(t *testing.T) {
	p := newTestPlatform(t)
	p.Login(true, "admin", "A-test-password-123")
	for _, path := range []string{"/api/jobs", "/api/jobs/" + strings.Repeat("a", 32) + "/view", "/api/settings"} {
		p.Expect(404, "GET", path, nil, nil)
	}
	state := p.Expect(200, "GET", "/api/state", nil, nil)
	if state["filesystems"] == nil || len(state) != 1 {
		t.Fatal(state)
	}
}
