package containers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"project-alpha/internal/platform"
)

func TestImportDryRunAndRepeat(t *testing.T) {
	h, f, cfg := fixture(t)
	f.c.Config.Labels = map[string]string{"project-alpha.owner": "alice"}
	var out bytes.Buffer
	if err := h.Import(context.Background(), ImportOptions{DryRun: true}, &out); err != nil {
		t.Fatal(err)
	}
	rows, _ := platform.ManagedContainers(h.db.SQL)
	if len(rows) != 0 || !strings.Contains(out.String(), "可导入 alice") || !strings.Contains(out.String(), "未归属") || strings.Contains(out.String(), "legacy-secret") {
		t.Fatalf("dry run: %s %+v", &out, rows)
	}
	for _, query := range []string{"SELECT COUNT(*) FROM audit", "SELECT COUNT(*) FROM managed_containers"} {
		var n int
		if err := h.db.SQL.QueryRow(query).Scan(&n); err != nil || n != 0 {
			t.Fatalf("dry run wrote data: %d %v", n, err)
		}
	}
	if err := h.Import(context.Background(), ImportOptions{Containers: []string{"alice", f.c.ID}}, &out); err != nil {
		t.Fatal(err)
	}
	rows, err := platform.ManagedContainers(h.db.SQL)
	if err != nil || len(rows) != 1 || rows[0].Owner != "" {
		t.Fatalf("import assigned an owner from the name or label: %+v %v", rows, err)
	}
	// A subsequent explicit assignment must survive repeated imports.
	if _, err := h.db.SQL.Exec("UPDATE owners SET owner='bob' WHERE container_id=?", f.c.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Import(context.Background(), ImportOptions{}, &out); err != nil {
		t.Fatal(err)
	}
	rows, _ = platform.ManagedContainers(h.db.SQL)
	if len(rows) != 1 || rows[0].Owner != "bob" || !strings.Contains(out.String(), "已登记跳过 1") {
		t.Fatalf("repeat import: %s %+v", &out, rows)
	}
	current, _ := loadConfig(h.db)
	if current != cfg {
		t.Fatal("unexpected settings change")
	}
}

func TestImportContinuesAfterRejectedContainer(t *testing.T) {
	h, f, _ := fixture(t)
	badID := strings.Repeat("b", 64)
	h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
		if args[0] == "ps" {
			return badID + "\n" + f.c.ID, nil
		}
		if args[0] == "container" && args[2] == badID {
			return "", fmt.Errorf("container disappeared")
		}
		return f.run(ctx, endpoint, args, input)
	}
	var out bytes.Buffer
	err := h.Import(context.Background(), ImportOptions{}, &out)
	rows, _ := platform.ManagedContainers(h.db.SQL)
	if err == nil || len(rows) != 1 || !strings.Contains(out.String(), "container disappeared") || !strings.Contains(out.String(), "导入 1") {
		t.Fatalf("partial import: %v %s %+v", err, &out, rows)
	}
}

func TestImportRejectsChangesDuringScan(t *testing.T) {
	for _, change := range []string{"daemon", "config", "stopped", "replacement"} {
		t.Run(change, func(t *testing.T) {
			h, f, _ := fixture(t)
			inspections := 0
			h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
				if args[0] == "container" {
					inspections++
				}
				result, err := f.run(ctx, endpoint, args, input)
				if args[0] == "container" && inspections == 1 {
					switch change {
					case "daemon":
						f.daemonID = "changed"
					case "config":
						f.c.Config.Image = "changed"
					case "stopped":
						f.c.State.Running = false
					case "replacement":
						f.c.ID = strings.Repeat("b", 64)
					}
				}
				return result, err
			}
			if err := h.Import(context.Background(), ImportOptions{}, io.Discard); err == nil {
				t.Fatal("accepted changed container")
			}
			rows, _ := platform.ManagedContainers(h.db.SQL)
			if len(rows) != 0 {
				t.Fatal("registered changed container")
			}
		})
	}
}

func TestImportRegistrationRollback(t *testing.T) {
	h, _, cfg := fixture(t)
	if _, err := h.db.SQL.Exec("CREATE TRIGGER reject_owner BEFORE INSERT ON owners BEGIN SELECT RAISE(ABORT,'ownership failure'); END"); err != nil {
		t.Fatal(err)
	}
	err := h.Import(context.Background(), ImportOptions{Endpoint: "unix:///tmp/other.sock"}, io.Discard)
	rows, _ := platform.ManagedContainers(h.db.SQL)
	current, _ := loadConfig(h.db)
	var audits int
	if e := h.db.SQL.QueryRow("SELECT COUNT(*) FROM audit").Scan(&audits); e != nil {
		t.Fatal(e)
	}
	if err == nil || !strings.Contains(err.Error(), "ownership failure") || len(rows) != 0 || current != cfg || audits != 0 {
		t.Fatalf("non-atomic registration: %v %+v %+v audits=%d", err, rows, current, audits)
	}
}

func TestImportRechecksManagedEndpointAtCommit(t *testing.T) {
	first, docker, cfg := fixture(t)
	db, err := platform.OpenExistingDatabase(first.db.Directory, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	second := NewHandler(db)
	other := *docker
	other.daemonID, other.c.ID = "daemon-b", strings.Repeat("b", 64)
	registered := false
	second.docker.run = func(ctx context.Context, endpoint string, args []string, in string) (string, error) {
		if !registered {
			// The original socket gains a record without changing the settings.
			if err := first.Import(ctx, ImportOptions{}, io.Discard); err != nil {
				t.Fatal(err)
			}
			registered = true
		}
		return other.run(ctx, endpoint, args, in)
	}
	err = second.Import(t.Context(), ImportOptions{Endpoint: "unix:///run/second.sock"}, io.Discard)
	if !registered || err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Fatal("interleaved import changed the socket", err)
	}
	if rows, err := platform.ManagedContainers(db.SQL); err != nil || len(rows) != 1 || rows[0].ID != docker.c.ID {
		t.Fatal("wrong records after competing imports", err, rows)
	}
	if current, err := loadConfig(db); err != nil || current != cfg {
		t.Fatal("wrong settings after competing imports", err, current)
	}
}

func TestImportConnectionAndListFailure(t *testing.T) {
	for _, action := range []string{"info", "ps"} {
		t.Run(action, func(t *testing.T) {
			h, f, _ := fixture(t)
			f.failAction = action
			if err := h.Import(context.Background(), ImportOptions{}, io.Discard); err == nil {
				t.Fatal("missing Docker error")
			}
			rows, _ := platform.ManagedContainers(h.db.SQL)
			if len(rows) != 0 {
				t.Fatal("registered after failure")
			}
		})
	}
}
