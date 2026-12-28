package containers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/platform"
)

func TestMissingMemberContainerRetiresOnlyTheClaim(t *testing.T) {
	for _, mode := range []string{"create", "adopt", "adopt-key-failed"} {
		t.Run(mode, func(t *testing.T) {
			h, f, cfg := fixture(t)
			id := strings.Repeat("1", 32)
			if mode == "create" {
				f.absent = true
				if code, body := memberCall(h, "PUT", id); code != 200 {
					t.Fatal(code, body)
				}
			} else {
				adopt(t, h)
				want := 200
				if mode == "adopt-key-failed" {
					f.failAction = "exec"
					want = 409
				}
				if code, body := adoptionCall(h, id, "bob", f.c.ID); code != want {
					t.Fatal(code, body)
				}
				f.failAction = ""
			}
			name := strings.TrimPrefix(f.c.Name, "/")
			sentinel := filepath.Join(cfg.BaseDir, name, "workspace", "training-data")
			if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.absent = true
			f.calls = nil
			if code, _ := memberCall(h, "PATCH", id); code != 409 {
				t.Fatal("key rotation accepted a missing container", code)
			}
			for range 2 {
				if code, body := memberCall(h, "DELETE", id); code != 200 {
					t.Fatal(code, body)
				}
			}
			for _, args := range f.calls {
				switch args[0] {
				case "info", "ps", "container":
				default:
					t.Fatalf("unexpected Docker mutation: %v", args)
				}
			}
			checkMemberClaim(t, h, id, f.c.ID, "", true)
			if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
				t.Fatal("lost member data", err)
			}
			if code, body := call(h, "POST", "/api/containers/"+f.c.ID+"/release", `{"confirm":"`+name+`"}`, admin); code != 200 {
				t.Fatal(code, body)
			}
		})
	}
}

func checkMemberClaim(t *testing.T, h *Handler, id, cid, wantOwner string, retired bool) {
	t.Helper()
	var owner string
	var deleted bool
	err := h.db.SQL.QueryRow(`SELECT c.owner,s.deleted FROM managed_containers c,member_container_slots s
 WHERE c.id=? AND s.member_id=?`, cid, id).Scan(&owner, &deleted)
	if err != nil || owner != wantOwner || deleted != retired {
		t.Fatalf("owner=%q deleted=%v err=%v", owner, deleted, err)
	}
}

func TestMemberReleaseUsesRecordedEndpointAfterDrift(t *testing.T) {
	for _, state := range []string{"running", "missing"} {
		t.Run(state, func(t *testing.T) {
			h, f, cfg := fixture(t)
			id := strings.Repeat("1", 32)
			f.absent = true
			other := *f
			if code, body := memberCall(h, "PUT", id); code != 200 {
				t.Fatal(code, body)
			}
			otherMember := strings.Repeat("2", 32)
			other.c.ID, other.daemonID = strings.Repeat("b", 64), "daemon-b"
			h.docker.run = other.run
			if code, body := memberCallAs(h, "PUT", otherMember, "carol"); code != 200 {
				t.Fatal(code, body)
			}
			// A retry on the original daemon used to leave records on both sockets.
			const current = "unix:///run/other.sock"
			if _, err := h.db.SQL.Exec(`UPDATE container_records SET endpoint=? WHERE id=?;
 UPDATE member_container_slots SET plan=json_set(plan,'$.endpoint',?) WHERE member_id=?;
 UPDATE container_settings SET value=json_set(value,'$.endpoint',?)`, current, other.c.ID, current, otherMember, current); err != nil {
				t.Fatal(err)
			}
			if code, body := memberCallAs(h, "PUT", otherMember, "carol"); code != 200 {
				t.Fatal("could not retrieve existing assignment on the current socket", code, body)
			}
			f.absent = state == "missing"
			writes := 0
			h.docker.run = func(ctx context.Context, endpoint string, args []string, in string) (string, error) {
				if endpoint != cfg.Endpoint {
					t.Fatal("contacted a different daemon", endpoint)
				}
				if args[0] == "exec" {
					writes++
				}
				return f.run(ctx, endpoint, args, in)
			}
			if code, body := memberCall(h, "DELETE", id); code != 200 {
				t.Fatal(code, body)
			}
			if f.absent && writes != 0 || !f.absent && writes != 1 {
				t.Fatal("unexpected key revocations", writes)
			}
			checkMemberClaim(t, h, id, f.c.ID, "", true)
			checkMemberClaim(t, h, otherMember, other.c.ID, "carol", false)
			if endpoint, err := platform.ContainerEndpoint(h.db.SQL); err != nil || endpoint != current {
				t.Fatal("changed the configured endpoint", endpoint, err)
			}
		})
	}
}

func TestMemberReleaseRequiresConclusiveInventory(t *testing.T) {
	for _, failure := range []string{
		"stopped", "inspect-failed", "list-failed", "short-id", "same-name",
		"daemon", "daemon-changed", "endpoint-changed", "record-changed", "slot-changed",
		"linked", "mounted", "audit-failed",
	} {
		t.Run(failure, func(t *testing.T) {
			h, f, _ := fixture(t)
			adopt(t, h)
			id := strings.Repeat("2", 32)
			if code, body := adoptionCall(h, id, "bob", f.c.ID); code != 200 {
				t.Fatal(code, body)
			}
			cid := f.c.ID
			f.absent = true
			f.calls = nil
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := h.db.SQL.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			switch failure {
			case "stopped":
				f.absent, f.c.State.Running, f.c.State.Status = false, false, "exited"
			case "inspect-failed":
				f.absent, f.failAction = false, "container"
			case "list-failed":
				f.failAction = "ps"
			case "same-name":
				f.absent, f.c.ID = false, strings.Repeat("b", 64)
			case "daemon":
				f.daemonID = "another-daemon"
			case "linked":
				exec("INSERT INTO link_claims(container) VALUES(?)", cid)
			case "mounted":
				exec(`INSERT INTO node_service_mounts(container_id,endpoint,daemon,owner,name,socket_path)
 SELECT id,endpoint,daemon,owner,name,'/run/test.sock' FROM managed_containers`)
			case "audit-failed":
				exec(`CREATE TRIGGER fail_unassign BEFORE INSERT ON audit WHEN NEW.action='member.containers.unassign'
 BEGIN SELECT RAISE(ABORT,'audit failed'); END`)
			}
			h.docker.run = func(ctx context.Context, endpoint string, args []string, in string) (string, error) {
				switch args[0] {
				case "ps":
					switch failure {
					case "short-id":
						return "012345678abc unknown\n", nil
					case "daemon-changed":
						f.daemonID = "replacement"
					case "endpoint-changed":
						exec(`UPDATE container_settings SET value=json_set(value,'$.endpoint','unix:///tmp/new.sock')`)
					case "record-changed":
						exec("UPDATE container_records SET fingerprint='changed'")
					case "slot-changed":
						exec("UPDATE member_container_slots SET container_id=?", strings.Repeat("c", 64))
					}
				case "info", "container":
				default:
					t.Errorf("unexpected mutation %v", args)
					return "", errors.New("unexpected mutation")
				}
				return f.run(ctx, endpoint, args, in)
			}
			if code, body := memberCall(h, "DELETE", id); code != 409 {
				t.Fatal("unexpected release result", code, body)
			}
			checkMemberClaim(t, h, id, cid, "bob", false)
		})
	}
}
