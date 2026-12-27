package containers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"project-alpha/internal/platform"

	"project-alpha/internal/httpapi"
)

func adoptionCall(h *Handler, id, username, target string) (int, string) {
	records, _ := platform.ManagedContainers(h.db.SQL)
	owner := ""
	for _, r := range records {
		if r.ID == target {
			owner = r.Owner
		}
	}
	raw, _ := json.Marshal(map[string]string{"expected_owner": owner, "username": username, "ssh_public_key": memberKey, "password": "Member-password-123", "mode": "adopt", "container_id": target})
	return call(h, "PUT", "/api/containers/members/"+id, string(raw), admin)
}

func TestMemberAdoptionPreservesContainerAndRetriesKeyInstall(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	original := f.c.Fingerprint()
	id := strings.Repeat("1", 32)
	f.calls = nil
	f.inputs = nil
	f.failAction = "exec"
	if status, _ := adoptionCall(h, id, "bob", f.c.ID); status == 200 {
		t.Fatal("key installation should fail")
	}
	var target string
	if err := h.db.SQL.QueryRow("SELECT container_id FROM member_container_slots WHERE member_id=?", id).Scan(&target); err != nil || target != f.c.ID {
		t.Fatalf("lost claim: %s %v", target, err)
	}
	// Even while SSH installation is unfinished, a second user cannot take it.
	if status, body := adoptionCall(h, strings.Repeat("2", 32), "carol", f.c.ID); status == 200 || !strings.Contains(body, "已领养") {
		t.Fatalf("second claim: %d %s", status, body)
	}
	f.failAction = ""
	for range 2 {
		if status, body := adoptionCall(h, id, "bob", f.c.ID); status != 200 {
			t.Fatalf("retry: %d %s", status, body)
		}
	}
	if f.c.Fingerprint() != original {
		t.Fatal("adoption changed configuration")
	}
	for i, args := range f.calls {
		if args[0] != "info" && args[0] != "container" && args[0] != "exec" && args[0] != "ps" {
			t.Fatalf("adoption changed lifecycle: %v", args)
		}
		if strings.Contains(strings.Join(args, " "), "chpasswd") || strings.Contains(f.inputs[i], "Member-password-123") {
			t.Fatal("adoption reset password")
		}
	}
	records, _ := platform.ManagedContainers(h.db.SQL)
	if len(records) != 1 || records[0].Owner != "bob" {
		t.Fatalf("wrong ownership: %+v", records)
	}
	// Recorded identity must not follow a name reused by another container.
	f.c.Config.Image = "changed-image"
	if status, _ := adoptionCall(h, id, "bob", f.c.ID); status == 200 {
		t.Fatal("accepted changed identity")
	}
}

func TestAdoptionRejectsSecondContainerForOwner(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	records, _ := platform.ManagedContainers(h.db.SQL)
	existing := records[0]
	existing.ID = strings.Repeat("d", 64)
	existing.Name = "another"
	existing.Owner = "bob"
	if err := saveManaged(h.db, existing, "admin", ""); err != nil {
		t.Fatal(err)
	}
	before := len(f.calls)
	if status, _ := adoptionCall(h, strings.Repeat("1", 32), "bob", f.c.ID); status == 200 {
		t.Fatal("accepted second container")
	}
	if len(f.calls) != before {
		t.Fatal("mutated Docker before checking existing owner")
	}
}

func TestCandidatesListOnlyManagedContainersWithoutDocker(t *testing.T) {
	h, f, _ := fixture(t)
	id := strings.Repeat("3", 32)
	candidates, err := candidates(h.db.SQL)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(candidates)
	if strings.Contains(string(raw), f.c.ID) {
		t.Fatal("unmanaged Docker container offered for adoption")
	}
	adopt(t, h)
	if status, out := adoptionCall(h, id, "bob", f.c.ID); status != 200 {
		t.Fatalf("adoption: %d %s", status, out)
	}
	// Once managed, the container remains listed with its claim even if Docker
	// cannot be queried; unrelated live containers are never enumerated.
	f.failAction = "ps"
	f.calls = nil
	status, listed := call(h, "GET", "/api/containers/candidates", "", admin)
	var result struct {
		Containers []httpapi.ContainerCandidate `json:"containers"`
	}
	if err := json.Unmarshal([]byte(listed), &result); err != nil {
		t.Fatal(err)
	}
	if status != 200 || len(result.Containers) != 1 || result.Containers[0].ID != f.c.ID || result.Containers[0].MemberID != id || result.Containers[0].ClaimedBy != "bob" {
		t.Fatalf("managed claim missing: %d %s", status, listed)
	}
	if len(f.calls) != 0 {
		t.Fatalf("candidate list queried Docker: %v", f.calls)
	}
}

func TestUnmanagedAdoptionRejectsWithoutReservation(t *testing.T) {
	h, f, _ := fixture(t)
	id := strings.Repeat("4", 32)
	if status, out := adoptionCall(h, id, "bob", f.c.ID); status == 200 || !strings.Contains(out, "请先通过 CLI 导入") {
		t.Fatalf("unmanaged adoption: %d %s", status, out)
	}
	var slots int
	if err := h.db.SQL.QueryRow("SELECT count(*) FROM member_container_slots").Scan(&slots); err != nil || slots != 0 {
		t.Fatalf("rejected adoption left a reservation: %d %v", slots, err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unmanaged adoption called Docker: %v", f.calls)
	}
	// After an explicit import, the same member can claim the container.
	adopt(t, h)
	if status, out := adoptionCall(h, id, "bob", f.c.ID); status != 200 {
		t.Fatalf("adoption after import: %d %s", status, out)
	}
}

func TestConcurrentAdoptionAcrossHandlersHasOneWinner(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	other := NewHandler(h.db)
	other.docker.run = f.run
	target := f.c.ID
	type result struct {
		status int
		body   string
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for i, handler := range []*Handler{h, other} {
		go func(i int, handler *Handler) {
			<-start
			status, body := adoptionCall(handler, strings.Repeat(string(rune('5'+i)), 32), []string{"bob", "carol"}[i], target)
			results <- result{status, body}
		}(i, handler)
	}
	close(start)
	successes := 0
	for range 2 {
		r := <-results
		if r.status == 200 {
			successes++
		} else if !strings.Contains(r.body, "已领养") {
			t.Fatalf("unexpected conflict: %+v", r)
		}
	}
	if successes != 1 {
		t.Fatalf("adoption winners: %d", successes)
	}
	var slots int
	h.db.SQL.QueryRow("SELECT count(*) FROM member_container_slots WHERE deleted=0").Scan(&slots)
	if slots != 1 {
		t.Fatalf("conflicting claims persisted: %d", slots)
	}
}

func TestActiveMemberBlocksRemovalBeforeDockerAndInTransaction(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	id := strings.Repeat("6", 32)
	if status, body := adoptionCall(h, id, "bob", f.c.ID); status != 200 {
		t.Fatal(status, body)
	}
	records, _ := platform.ManagedContainers(h.db.SQL)
	before := len(f.calls)
	for _, action := range []string{"delete", "release"} {
		if code, body := call(h, "POST", "/api/containers/"+f.c.ID+"/"+action, `{"confirm":"alice"}`, admin); code != 409 || !strings.Contains(body, "已分配") {
			t.Fatal(code, body)
		}
		if err := h.db.RemoveManaged(records[0], "admin", action); err == nil {
			t.Fatal("active claim removed")
		}
	}
	if len(f.calls) != before {
		t.Fatal("called Docker before claim check")
	}
	if code, body := memberCall(h, "DELETE", id); code != 200 {
		t.Fatal(code, body)
	}
	if err := h.db.RemoveManaged(records[0], "admin", "release"); err != nil {
		t.Fatal(err)
	}
}

func TestUnclaimedRemovalAndReimport(t *testing.T) {
	for _, action := range []string{"delete", "release"} {
		t.Run(action, func(t *testing.T) {
			h, f, _ := fixture(t)
			adopt(t, h)
			if _, err := h.db.SQL.Exec("UPDATE owners SET owner='bob'"); err != nil {
				t.Fatal(err)
			}
			records, _ := platform.ManagedContainers(h.db.SQL)
			if err := h.db.RemoveManaged(records[0], "admin", action); err != nil {
				t.Fatal(err)
			}
			owner, err := h.db.ContainerOwner(f.c.ID, "unknown")
			if err != nil || action == "delete" && owner != "" || action == "release" && owner != "bob" {
				t.Fatal(owner, err)
			}
			if action == "release" {
				adopt(t, h)
				rows, err := platform.ManagedContainers(h.db.SQL)
				if err != nil || len(rows) != 1 || rows[0].Owner != "bob" {
					t.Fatal(rows, err)
				}
			}
		})
	}
}

func TestCreateRejectsOwnerOfUnimportedLiveContainer(t *testing.T) {
	h, f, cfg := fixture(t)
	_, err := h.lifecycle.create(context.Background(), cfg, CreateRequest{Name: "new-alice", Owner: "alice"}, "admin")
	if err == nil || !strings.Contains(err.Error(), "已有容器") {
		t.Fatalf("created a second container for the same owner: %v", err)
	}
	for _, args := range f.calls {
		if args[0] == "create" {
			t.Fatal("created before checking live ownership")
		}
	}
}

func reselectCall(h *Handler, id, previous, mode, target string) (int, string) {
	return call(h, "POST", httpapi.MemberContainerPrefix+id+"/reselect", httpapi.JSONText(map[string]string{"mode": mode, "username": "bob", "container_id": target, "previous_target_id": previous}), admin)
}

func TestReselectRequiresReleasedOwnershipAndAbsentTarget(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	id := strings.Repeat("1", 32)
	f.failAction = "exec"
	if code, _ := adoptionCall(h, id, "bob", f.c.ID); code != 409 {
		t.Fatal(code)
	}
	f.failAction = ""
	reject := func() {
		t.Helper()
		if code, body := reselectCall(h, id, f.c.ID, "create", ""); code != 409 {
			t.Fatal(code, body)
		}
	}
	reject()
	f.absent = true
	reject()
	// An old release can leave ownership and a slot even without a management row.
	if _, err := h.db.SQL.Exec("DELETE FROM container_records"); err != nil {
		t.Fatal(err)
	}
	reject()
	f.absent = false
	adopt(t, h)
	if code, body := adoptionCall(h, id, "bob", f.c.ID); code != 200 {
		t.Fatal(code, body)
	}
	if code, body := memberCall(h, "DELETE", id); code != 200 {
		t.Fatal(code, body)
	}
	if code, body := call(h, "POST", httpapi.ContainersPath+"/"+f.c.ID+"/release", `{"confirm":"alice"}`, admin); code != 200 {
		t.Fatal(code, body)
	}
	f.absent = true
	reject()
}

func TestReselectLostAdoptionReplaysAcrossRestart(t *testing.T) {
	for _, slot := range []string{"absent", "empty", "matching", "different", "retired"} {
		t.Run(slot, func(t *testing.T) {
			h, f, _ := fixture(t)
			id := strings.Repeat("7", 32)
			old := strings.Repeat("d", 64)
			adopt(t, h)
			if slot != "absent" {
				target := old
				if slot == "empty" {
					target = ""
				}
				if slot == "different" {
					target = strings.Repeat("b", 64)
				}
				if _, err := h.db.SQL.Exec("INSERT INTO member_container_slots VALUES(?,'bob','','adopt',?,?)", id, target, slot == "retired"); err != nil {
					t.Fatal(err)
				}
			}
			f.failAction = "ps"
			if code, _ := reselectCall(h, id, old, "adopt", f.c.ID); code != 409 {
				t.Fatal("unknown Docker state accepted")
			}
			f.failAction = ""
			for range 2 {
				h = NewHandler(h.db)
				h.docker.run = f.run
				code, body := reselectCall(h, id, old, "adopt", f.c.ID)
				if slot == "different" || slot == "retired" {
					if code != 409 {
						t.Fatal(code, body)
					}
					return
				}
				if code != 200 {
					t.Fatal(code, body)
				}
			}
			if code, _ := reselectCall(h, id, old, "create", ""); code != 409 {
				t.Fatal("replaced the new reservation with a stale request")
			}
			if code, body := adoptionCall(h, id, "bob", f.c.ID); code != 200 {
				t.Fatal(code, body)
			}
		})
	}
}
