package storage

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func TestMemberOnlineDirectoryOwnership(t *testing.T) {
	p, d := workspacePlatform(t)
	user := platform.User{Role: "viewer", Username: "member:alice"}
	audits := func() int {
		t.Helper()
		var count int
		if err := p.api.db.SQL.QueryRow("SELECT count(*) FROM audit").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	call := func(query string, want int) any {
		t.Helper()
		starts, stops, before := d.starts, d.stops, audits()
		status, data, err := p.api.memberDisk(httptest.NewRequest("GET", "/api/member-disk"+query, nil), user)
		if d.starts != starts || d.stops != stops || audits() != before {
			t.Fatalf("member GET %q changed the helper or audit log", query)
		}
		if e, ok := err.(*httpapi.Error); ok {
			status = e.Status
			if status == 503 && e.Message != "磁盘采集服务尚未就绪，请稍后重新连接" {
				t.Fatal(e)
			}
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
	setDiskOwner(t, p, d.ids[0], "alice")
	call("", 503)
	if _, _, err := p.api.manageWorkspace(t.Context(), "worker", workspaceRequest{Action: "start"}); err != nil {
		t.Fatal(err)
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
	done := p.api.workspaceNode.indexes.done()
	d.listener.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not disconnect")
	}
	call("", 503)
	call("?session="+d.id+"&usage=1", 409)
	call(mine, 409)
	setDiskOwner(t, p, d.ids[0], "bob")
	call(mine+"&after=previous", 403)
	call(mine, 403)
}

func TestMemberDiskRevokedDuringRead(t *testing.T) {
	for _, action := range []string{"open", "list"} {
		t.Run(action, func(t *testing.T) {
			p, d := workspacePlatform(t)
			user := platform.User{Role: "viewer", Username: "member:alice"}
			id := d.ids[0]
			setDiskOwner(t, p, id, "alice")
			if _, _, err := p.api.manageWorkspace(t.Context(), "worker", workspaceRequest{Action: "start"}); err != nil {
				t.Fatal(err)
			}
			query := ""
			if action == "list" {
				query = "?container=" + id + "&session=" + d.id
			}
			p.api.workspaceNode.run = func(ctx context.Context, args []string, timeout int) (string, error) {
				if action == "open" && args[2] == "container" && args[5] == targetFormat || action == "list" && args[2] == "exec" {
					setDiskOwner(t, p, id, "bob")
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

func setDiskOwner(t *testing.T, p *testPlatform, id, owner string) {
	t.Helper()
	db := p.api.db
	if err := db.Transaction(func(tx *sql.Tx) error { return platform.SetContainerOwner(tx, id, owner) }); err != nil {
		t.Fatal(err)
	}
}
