package cluster

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func TestReselectRequiresWorkerConfirmationAndOriginalChoice(t *testing.T) {
	for _, state := range []string{"ready", "failed"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			id, token := registerResource(t, f, "alice")
			awaitIdle(t, f, id)
			old, other, next := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
			nodeID := strings.Repeat("1", 32)
			var confirmations, creates atomic.Int32
			module := moduleFunc(func(_ http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
				if r.URL.Path == "/api/containers/candidates" {
					var rows []containerCandidate
					if state == "ready" && confirmations.Load() == 0 {
						rows = []containerCandidate{{ID: old, Name: "legacy"}}
					}
					return 200, map[string]any{"containers": rows}, nil
				}
				var req map[string]string
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return 0, nil, err
				}
				if r.URL.Path == httpapi.MemberContainerPrefix+id+"/reselect" {
					if r.Method != "POST" || u.ID != id || req["username"] != "alice" || req["previous_target_id"] != old || req["mode"] != "create" || len(req) != 4 {
						t.Error("invalid worker confirmation request")
					}
					switch confirmations.Add(1) {
					case 1:
						return 200, map[string]string{"mode": "create"}, nil
					case 2:
						if _, err := f.db.SQL.Exec("UPDATE member_node_resources SET target_id=? WHERE member_id=?", other, id); err != nil {
							t.Error(err)
						}
					}
					return 200, req, nil
				}
				cid := old
				if req["mode"] == "create" {
					creates.Add(1)
					cid = next
				}
				return 200, map[string]any{"id": cid, "port": 2222, "name": "workspace"}, nil
			})
			w, s := worker(t, nodeID, Inventory{}, module)
			add(t, f, w, s, "node")
			const path = "/api/members/me/containers"
			request := map[string]string{"node_id": nodeID, "mode": "adopt", "container_id": old}
			resp := selfCall(f, "POST", path, token, request)
			if state == "ready" {
				requireStatus(t, resp, 200)
			} else {
				requireStatus(t, resp, 409)
			}
			awaitIdle(t, f, id)
			awaitResource(t, f, id, nodeID, state)
			request = map[string]string{"node_id": nodeID, "mode": "create"}
			requireStatus(t, selfCall(f, "POST", path, token, request), 409)
			request["previous_state"] = state
			request["previous_target_id"] = old
			requireStatus(t, selfCall(f, "POST", path, token, request), 502)
			requireStatus(t, selfCall(f, "POST", path, token, request), 409)
			if creates.Load() != 0 || confirmations.Load() != 2 {
				t.Fatal("unconfirmed or stale replacement dispatched")
			}
			if _, err := f.db.SQL.Exec("UPDATE member_node_resources SET target_id=? WHERE member_id=?", old, id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.SQL.Exec(`CREATE TRIGGER fail_replace BEFORE INSERT ON audit WHEN NEW.action='member.container.request' BEGIN SELECT RAISE(ABORT,'audit failed'); END`); err != nil {
				t.Fatal(err)
			}
			requireStatus(t, selfCall(f, "POST", path, token, request), 500)
			awaitResource(t, f, id, nodeID, state)
			if _, err := f.db.SQL.Exec("DROP TRIGGER fail_replace"); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				requireStatus(t, selfCall(f, "POST", path, token, request), 200)
			}
			awaitIdle(t, f, id)
			if creates.Load() != 1 || confirmations.Load() != 4 {
				t.Fatal(creates.Load(), confirmations.Load())
			}
			var mode, target, cid string
			err := f.db.SQL.QueryRow("SELECT mode,target_id,container_id FROM member_node_resources WHERE member_id=?", id).Scan(&mode, &target, &cid)
			if err != nil || mode != "create" || target != "" || cid != next {
				t.Fatal(mode, target, cid, err)
			}
		})
	}
}
