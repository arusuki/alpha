package containers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

const memberKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"

func memberCall(h *Handler, method, id string) (int, string) {
	return memberCallAs(h, method, id, "bob")
}

func memberCallAs(h *Handler, method, id, username string) (int, string) {
	raw, _ := json.Marshal(map[string]string{"mode": "create", "username": username, "ssh_public_key": memberKey, "password": "Member-password-123"})
	return call(h, method, "/api/containers/members/"+id, string(raw), admin)
}

func TestMemberUnassignmentRollsBackOnOwnershipFailure(t *testing.T) {
	h, f, _ := fixture(t)
	f.absent = true
	id := strings.Repeat("1", 32)
	if status, body := memberCall(h, "PUT", id); status != 200 {
		t.Fatalf("create %d %s", status, body)
	}
	if _, err := h.db.SQL.Exec("CREATE TRIGGER reject_clear BEFORE UPDATE ON owners WHEN NEW.owner='' BEGIN SELECT RAISE(ABORT,'ownership unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	if status, _ := memberCall(h, "DELETE", id); status == 200 {
		t.Fatal("forgot ownership failure")
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil || len(records) != 1 || records[0].Owner != "bob" {
		t.Fatalf("changed ownership: %+v %v", records, err)
	}
	var deleted bool
	if err = h.db.SQL.QueryRow("SELECT deleted FROM member_container_slots WHERE member_id=?", id).Scan(&deleted); err != nil || deleted {
		t.Fatalf("lost retry slot: %v %v", deleted, err)
	}
}

func TestMemberRetryAfterCreateStartFailureAndUnassign(t *testing.T) {
	h, f, cfg := fixture(t)
	f.absent = true
	f.failAction = "start"
	id := strings.Repeat("b", 32)
	if status, _ := memberCall(h, "PUT", id); status == 200 {
		t.Fatal("expected start failure")
	}
	f.failAction = ""
	if status, body := memberCall(h, "PUT", id); status != 200 {
		t.Fatalf("retry %d %s", status, body)
	}
	if status, body := memberCall(h, "PUT", id); status != 200 || strings.Contains(body, "password") {
		t.Fatalf("repeat %d %s", status, body)
	}
	var plan string
	if err := h.db.SQL.QueryRow("SELECT plan FROM member_container_slots WHERE member_id=?", id).Scan(&plan); err != nil || strings.Contains(plan, "Member-password-123") {
		t.Fatalf("plan leaked password: %s %v", plan, err)
	}
	passwordWrites := 0
	for _, input := range f.inputs {
		if input == "root:Member-password-123\n" {
			passwordWrites++
		}
	}
	if passwordWrites != 1 {
		t.Fatalf("retry/reset password writes: %d", passwordWrites)
	}
	creates := 0
	keyWrites := 0
	for i, c := range f.calls {
		if c[0] == "create" {
			creates++
		}
		if strings.Contains(f.inputs[i], memberKey) {
			keyWrites++
		}
	}
	if creates != 1 || keyWrites != 1 {
		t.Fatalf("creates=%d keys=%d", creates, keyWrites)
	}
	sentinel := filepath.Join(cfg.BaseDir, "data", "shared")
	os.WriteFile(sentinel, []byte("keep"), 0o600)
	callsBeforeDelete := len(f.calls)
	for range 2 {
		if status, body := memberCall(h, "DELETE", id); status != 200 {
			t.Fatalf("delete %d %s", status, body)
		}
	}
	if len(f.calls) <= callsBeforeDelete || f.absent || !f.c.State.Running {
		t.Fatal("deletion must revoke keys and keep the container running")
	}
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil || len(records) != 1 || records[0].Owner != "" {
		t.Fatalf("container management/ownership: %+v %v", records, err)
	}
	if _, e := os.Stat(filepath.Join(cfg.BaseDir, "alpha-"+id)); e != nil {
		t.Fatalf("member data was removed: %v", e)
	}
	if raw, e := os.ReadFile(sentinel); e != nil || string(raw) != "keep" {
		t.Fatal("shared data removed")
	}
	if status, _ := memberCall(h, "PUT", id); status == 200 {
		t.Fatal("deleted identity recreated")
	}
	// A delayed repeat of the old deletion cannot clear a later assignment,
	// including a new member that reuses the same username.
	if _, err := h.db.SQL.Exec("UPDATE owners SET owner='bob'"); err != nil {
		t.Fatal(err)
	}
	if status, body := memberCall(h, "DELETE", id); status != 200 {
		t.Fatalf("repeat %d %s", status, body)
	}
	records, err = platform.ManagedContainers(h.db.SQL)
	if err != nil || records[0].Owner != "bob" {
		t.Fatalf("repeat changed later ownership: %+v %v", records, err)
	}
}

func TestMemberCreateFailureReusesOnlyMarkedDirectory(t *testing.T) {
	h, f, _ := fixture(t)
	f.absent = true
	f.failAction = "create"
	id := strings.Repeat("c", 32)
	if status, _ := memberCall(h, "PUT", id); status == 200 {
		t.Fatal("expected create failure")
	}
	f.failAction = ""
	if status, body := memberCall(h, "PUT", id); status != 200 {
		t.Fatalf("retry %d %s", status, body)
	}
}

func TestMemberRecoversDockerSuccessBeforeDatabaseWrite(t *testing.T) {
	h, f, _ := fixture(t)
	f.absent = true
	id := strings.Repeat("d", 32)
	if status, body := memberCall(h, "PUT", id); status != 200 {
		t.Fatalf("create %d %s", status, body)
	}
	if _, e := h.db.SQL.Exec("DELETE FROM container_records"); e != nil {
		t.Fatal(e)
	}
	if status, body := memberCall(h, "PUT", id); status != 200 {
		t.Fatalf("recover %d %s", status, body)
	}
	creates := 0
	for _, c := range f.calls {
		if c[0] == "create" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatal("duplicate create")
	}
}

func TestMemberDeletePreservesOwnershipWhenDaemonUnavailable(t *testing.T) {
	h, f, _ := fixture(t)
	f.absent = true
	id := strings.Repeat("e", 32)
	if status, body := memberCall(h, "PUT", id); status != 200 {
		t.Fatalf("create %d %s", status, body)
	}
	f.failAction = "info"
	if status, _ := memberCall(h, "DELETE", id); status == 200 {
		t.Fatal("deletion succeeded without revoking keys")
	}
	records, e := platform.ManagedContainers(h.db.SQL)
	if e != nil || len(records) != 1 || records[0].Owner != "bob" {
		t.Fatal("record/ownership lost")
	}
	f.failAction = ""
	if status, body := memberCall(h, "DELETE", id); status != 200 {
		t.Fatalf("cleanup retry %d %s", status, body)
	}
}

func TestMemberCannotClaimOtherManagedContainer(t *testing.T) {
	h, f, _ := fixture(t)
	id := strings.Repeat("f", 32)
	f.c.Name = "/alpha-" + id
	// A pre-existing record with a guessed allocation name is not an allocation.
	r := Record{ID: f.c.ID, Endpoint: "unix:///var/run/docker.sock", Daemon: f.daemonID, Name: "alpha-" + id, Owner: "someone-else", Fingerprint: f.c.Fingerprint(), Origin: "create"}
	if e := saveManaged(h.db, r, "admin", ""); e != nil {
		t.Fatal(e)
	}
	if status, _ := memberCall(h, "PUT", id); status == 200 {
		t.Fatal("claimed another member's container")
	}
	for _, c := range f.calls {
		if c[0] == "exec" || c[0] == "start" || c[0] == "rm" {
			t.Fatalf("mutated unrelated container: %v", c)
		}
	}
}

func TestMemberKeyPatchAndDelete(t *testing.T) {
	h, f, _ := fixture(t)
	f.absent = true
	id := strings.Repeat("9", 32)
	if code, body := memberCall(h, "PUT", id); code != 200 {
		t.Fatal(code, body)
	}
	// Existing public fixture; never generate test keys.
	other := "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBIvR3cOir2XFsX4NiA4QO1JKQ7c87emaiV0rBXS3fiseEt0seHFTvuv2Tl0Zz5jQJS1Ko0oVLFAQZ4BtLtn6hKg="
	patch := func(keys string) (int, string) {
		raw, _ := json.Marshal(map[string]string{"username": "bob", "ssh_public_key": keys})
		return call(h, "PATCH", "/api/containers/members/"+id, string(raw), admin)
	}
	before := len(f.inputs)
	if code, body := patch(memberKey + "\n" + other); code != 200 {
		t.Fatal(code, body)
	}
	if !strings.Contains(f.inputs[len(f.inputs)-1], memberKey) || !strings.Contains(f.inputs[len(f.inputs)-1], other) {
		t.Fatal("keys not delivered", f.inputs[before:])
	}
	if code, body := patch(other); code != 200 {
		t.Fatal(code, body)
	}
	if strings.Contains(f.inputs[len(f.inputs)-1], memberKey) {
		t.Fatal("old key delivered")
	}
	f.failAction = "exec"
	if code, _ := memberCall(h, "DELETE", id); code == 200 {
		t.Fatal("ignored key removal failure")
	}
	records, _ := platform.ManagedContainers(h.db.SQL)
	if records[0].Owner != "bob" {
		t.Fatal("released ownership before revocation")
	}
	f.failAction = ""
	if code, body := memberCall(h, "DELETE", id); code != 200 {
		t.Fatal(code, body)
	}
	if f.inputs[len(f.inputs)-1] != "" {
		t.Fatal("deletion installed a key")
	}
	if code, _ := patch(other); code == 200 {
		t.Fatal("accepted patch after deletion")
	}
}

func TestMemberRetryReplansBeforeDockerAndRecoversLostReply(t *testing.T) {
	h, f, cfg := fixture(t)
	f.absent = true
	f.failAction = "create"
	id := strings.Repeat("4", 32)
	if code, _ := memberCall(h, "PUT", id); code == 200 {
		t.Fatal("create unexpectedly succeeded")
	}
	first, err := loadMemberPlan(h.db.SQL, id)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(first.Request.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg.Image = "new:latest"
	cfg.BaseDir = t.TempDir()
	if code, body := call(h, "PUT", "/api/containers/settings", httpapi.JSONText(cfg), admin); code != 200 {
		t.Fatal(code, body)
	}
	f.failAction = ""
	restarted := NewHandler(h.db)
	restarted.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
		if args[0] != "create" {
			return f.run(ctx, endpoint, args, input)
		}
		next, e := loadMemberPlan(h.db.SQL, id)
		if e != nil || next.Request.Port == first.Request.Port || next.Request.Port == 0 || next.Request.Image != cfg.Image || next.Gate != first.Gate || next.BaseDir != first.BaseDir || next.Daemon != first.Daemon || next.Endpoint != first.Endpoint || next.Request.Name != first.Request.Name || next.Request.Owner != first.Request.Owner || strings.Contains(next.raw, "Member-password-123") {
			t.Fatal("incomplete or stale plan", e)
		}
		if _, e = f.run(ctx, endpoint, args, input); e != nil {
			t.Fatal(e)
		}
		return "", context.DeadlineExceeded
	}
	if code, _ := memberCall(restarted, "PUT", id); code == 200 {
		t.Fatal("expected lost reply")
	}
	again := NewHandler(h.db)
	again.docker.run = f.run
	if code, body := memberCall(again, "PUT", id); code != 200 {
		t.Fatal(code, body)
	}
	creates := 0
	for _, args := range f.calls {
		if args[0] == "create" {
			creates++
		}
	}
	if creates != 2 {
		t.Fatalf("recovery issued a duplicate create, calls=%d", creates)
	}
}

func TestMemberRetryRequiresOriginalSlotDirectoryAndDaemon(t *testing.T) {
	for _, failure := range []string{"unmarked", "symlink", "daemon", "slot-changed", "managed-row"} {
		t.Run(failure, func(t *testing.T) {
			h, f, cfg := fixture(t)
			f.absent = true
			f.failAction = "create"
			id := strings.Repeat("5", 32)
			if code, _ := memberCall(h, "PUT", id); code == 200 {
				t.Fatal("missing initial failure")
			}
			plan, err := loadMemberPlan(h.db.SQL, id)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(cfg.BaseDir, plan.Request.Name, ".project-alpha-member")
			switch failure {
			case "unmarked":
				err = os.Remove(marker)
			case "symlink":
				err = os.Rename(marker, marker+".saved")
				if err == nil {
					err = os.Symlink(marker+".saved", marker)
				}
			case "daemon":
				f.daemonID = "different"
			default:
				h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
					if args[0] == "image" {
						if failure == "slot-changed" {
							_, err = h.db.SQL.Exec("UPDATE member_container_slots SET plan=plan||' '")
						} else {
							err = saveManaged(h.db, Record{ID: f.c.ID, Name: plan.Request.Name, Endpoint: cfg.Endpoint, Daemon: f.daemonID, Owner: "other"}, "admin", "")
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					return f.run(ctx, endpoint, args, input)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			f.failAction = ""
			if code, _ := memberCall(h, "PUT", id); code != 409 {
				t.Fatal(code)
			}
			for _, args := range f.calls {
				if args[0] == "create" || args[0] == "rm" {
					t.Fatal("mutated after failed verification")
				}
			}
		})
	}
}

func TestMemberRetryDoesNotReplanExistingContainer(t *testing.T) {
	h, f, cfg := fixture(t)
	id := strings.Repeat("8", 32)
	f.absent = true
	f.failAction = "start"
	if code, _ := memberCall(h, "PUT", id); code != 409 {
		t.Fatal(code)
	}
	before, err := platform.MemberPlan(h.db.SQL, id)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Image = "other:latest"
	if code, body := call(h, "PUT", "/api/containers/settings", httpapi.JSONText(cfg), admin); code != 200 {
		t.Fatal(code, body)
	}
	f.calls = nil
	f.failAction = ""
	f.c.Config.Image = cfg.Image
	if code, _ := memberCall(h, "PUT", id); code != 409 {
		t.Fatal("accepted a changed fingerprint")
	}
	if after, err := platform.MemberPlan(h.db.SQL, id); err != nil || after != before {
		t.Fatal("mutated an existing plan", err)
	}
	for _, args := range f.calls {
		if args[0] != "info" && args[0] != "container" {
			t.Fatal("mutated a mismatched container", args)
		}
	}
}

func TestPendingMemberPlanPinsDockerEndpoint(t *testing.T) {
	for _, finish := range []string{"retire", "retry"} {
		t.Run(finish, func(t *testing.T) {
			h, f, original := fixture(t)
			f.absent, f.failAction = true, "create"
			id := strings.Repeat("6", 32)
			if code, _ := memberCall(h, "PUT", id); code != 409 {
				t.Fatal("expected initial creation failure")
			}
			other := original
			other.Endpoint = "unix:///run/second.sock"
			save := func(cfg Config, want int) {
				t.Helper()
				code, body := call(h, "PUT", "/api/containers/settings", httpapi.JSONText(cfg), admin)
				if code != want || want == 409 && !strings.Contains(body, "endpoint") {
					t.Fatal(code, body)
				}
			}
			f.calls, f.failAction = nil, ""
			save(other, 409)
			for _, dry := range []bool{true, false} {
				if err := h.Import(t.Context(), ImportOptions{Endpoint: other.Endpoint, DryRun: dry}, io.Discard); err == nil || !strings.Contains(err.Error(), "endpoint") {
					t.Fatal("import ignored pending plan", dry, err)
				}
			}
			if cfg, err := loadConfig(h.db); err != nil || cfg != original || len(f.calls) != 0 {
				t.Fatal("rejected switch affected settings or contacted Docker", cfg, err, f.calls)
			}
			if finish == "retire" {
				if code, body := memberCall(h, "DELETE", id); code != 200 {
					t.Fatal(code, body)
				}
				save(other, 200)
				return
			}

			// The original setting may already disagree with a persisted plan or record.
			drift := func() {
				t.Helper()
				if _, err := h.db.SQL.Exec("UPDATE container_settings SET value=?", httpapi.JSONText(other)); err != nil {
					t.Fatal(err)
				}
			}
			drift()
			if code, body := memberCall(h, "PUT", id); code != 409 || !strings.Contains(body, "endpoint") || len(f.calls) != 0 {
				t.Fatal("retried on a different endpoint", code, body, f.calls)
			}
			save(original, 200)
			if code, body := memberCall(h, "PUT", id); code != 200 {
				t.Fatal(code, body)
			}
			save(other, 409)
			drift()
			save(original, 200)
			if cfg, err := loadConfig(h.db); err != nil || cfg != original {
				t.Fatal("could not repair endpoint drift", cfg, err)
			}
		})
	}
}

func TestEndpointDriftRemainsRepairable(t *testing.T) {
	for _, existing := range []string{"pending", "managed"} {
		t.Run(existing, func(t *testing.T) {
			h, f, original := fixture(t)
			f.absent = true
			want := 200
			if existing == "pending" {
				f.failAction, want = "create", 409
			}
			if code, body := memberCall(h, "PUT", strings.Repeat("1", 32)); code != want {
				t.Fatal(code, body)
			}
			inFlight := strings.Repeat("2", 32)
			if err := h.db.ReserveMemberSlot(inFlight, "carol", "create", ""); err != nil {
				t.Fatal(err)
			}
			other := original
			other.Endpoint = "unix:///run/other.sock"
			if _, err := h.db.SQL.Exec("UPDATE container_settings SET value=?", httpapi.JSONText(other)); err != nil {
				t.Fatal(err)
			}
			f.calls, f.failAction = nil, ""
			newID := strings.Repeat("3", 32)
			if code, body := memberCallAs(h, "PUT", newID, "dave"); code != 409 || !strings.Contains(body, "endpoint") {
				t.Fatal("reserved a new member on a conflicting endpoint", code, body)
			}
			if code, body := call(h, "POST", "/api/containers", `{"name":"trial","owner":"erin"}`, admin); code != 409 || !strings.Contains(body, "endpoint") {
				t.Fatal("attempted admin creation on a conflicting endpoint", code, body)
			}
			if _, err := platform.MemberPlan(h.db.SQL, newID); !errors.Is(err, sql.ErrNoRows) || len(f.calls) != 0 {
				t.Fatal("preflight left a slot or contacted Docker", err, f.calls)
			}
			change := platform.AdoptionChange{Username: "dave", Previous: strings.Repeat("d", 64), Mode: "create"}
			if code, body := call(h, "POST", httpapi.MemberContainerPrefix+newID+"/reselect", httpapi.JSONText(change), admin); code != 409 || !strings.Contains(body, "endpoint") {
				t.Fatal("reselected creation on a conflicting endpoint", code, body)
			}
			if _, err := platform.MemberPlan(h.db.SQL, newID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("failed reselection left a slot", err)
			}
			// An in-flight request must also be rejected at each write.
			plan := memberPlan{Endpoint: other.Endpoint, Request: CreateRequest{MemberID: inFlight, Owner: "carol", Name: "alpha-" + inFlight}}
			if err := saveMemberPlan(h.db, "", plan); err == nil || !strings.Contains(err.Error(), "endpoint") {
				t.Fatal("saved conflicting plan", err)
			}
			record := Record{ID: strings.Repeat("b", 64), Name: "trial", Owner: "erin", Endpoint: other.Endpoint}
			if err := saveManaged(h.db, record, "admin", ""); err == nil || !strings.Contains(err.Error(), "endpoint") {
				t.Fatal("saved conflicting container", err)
			}
			if code, body := call(h, "PUT", "/api/containers/settings", httpapi.JSONText(original), admin); code != 200 {
				t.Fatal("cannot restore original endpoint", code, body)
			}
		})
	}
}

func TestCreateRechecksEndpointAtEachWrite(t *testing.T) {
	for _, member := range []bool{true, false} {
		h, f, cfg := fixture(t)
		f.absent = true
		other := NewHandler(h.db)
		h.docker.run = func(ctx context.Context, endpoint string, args []string, in string) (string, error) {
			if args[0] == "image" {
				next := cfg
				next.Endpoint = "unix:///run/second.sock"
				if code, body := call(other, "PUT", "/api/containers/settings", httpapi.JSONText(next), admin); code != 200 {
					t.Fatal("switch before the plan or management write", code, body)
				}
			}
			if args[0] == "start" || member && args[0] == "create" {
				t.Fatal("created or started on an obsolete endpoint", args[0])
			}
			return f.run(ctx, endpoint, args, in)
		}
		if member {
			id := strings.Repeat("7", 32)
			if code, body := memberCall(h, "PUT", id); code != 409 {
				t.Fatal(code, body)
			}
			if plan, err := platform.MemberPlan(h.db.SQL, id); err != nil || plan != "" {
				t.Fatal("persisted an obsolete plan", err)
			}
		} else if _, err := h.lifecycle.create(t.Context(), cfg, CreateRequest{Name: "trial", Owner: "bob"}, "admin"); err == nil || !strings.Contains(err.Error(), "endpoint") {
			t.Fatal("registered a stale endpoint", err)
		}
		var n int
		if err := h.db.SQL.QueryRow("SELECT (SELECT count(*) FROM owners)+(SELECT count(*) FROM container_records)").Scan(&n); err != nil || n != 0 || !f.absent {
			t.Fatal("stale registration did not roll back", err, n, f.absent)
		}
	}
}
