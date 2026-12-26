package containers

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func TestOwnershipUsesCurrentRecords(t *testing.T) {
	db, err := platform.OpenDatabase(t.TempDir(), func(tx *sql.Tx) error {
		for _, path := range []string{"../storage/schema.sql", "schema.sql"} {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(string(b)); err != nil {
				return err
			}
		}
		if err := platform.InstallRootlessOwners(tx); err != nil {
			return err
		}
		if err := platform.InstallInterconnect(tx, "worker"); err != nil {
			return err
		}
		if err := platform.InstallNodeServices(tx); err != nil {
			return err
		}
		return platform.InstallContainerOwnership(tx)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if err = db.Transaction(func(tx *sql.Tx) error { return platform.SetContainerOwner(tx, a, "alice") }); err != nil {
		t.Fatal(err)
	}
	err = db.Transaction(func(tx *sql.Tx) error { return platform.SetContainerOwner(tx, b, "alice") })
	if e, ok := err.(*httpapi.Error); !ok || e.Status != 409 {
		t.Fatalf("duplicate assignment should conflict, got %v", err)
	}
	if _, err = db.SQL.Exec("INSERT INTO rootless_container_owners VALUES(?,?,1,'admin')", b, a); err != nil {
		t.Fatal(err)
	}
	if err = db.Transaction(func(tx *sql.Tx) error { return platform.SetContainerOwner(tx, b, "bob") }); err == nil {
		t.Fatal("rootless child took a primary slot")
	}
	if err = releaseMember(db, "member", "alice", "admin"); err != nil {
		t.Fatal(err)
	}
	rows, err := platform.ContainerOwners(db.SQL)
	if err != nil {
		t.Fatal(err)
	}
	if owner, ok := rows[b]; !ok || owner != "" {
		t.Fatal("rootless ownership not revoked", rows)
	}
	if _, err = db.SQL.Exec("DELETE FROM rootless_container_owners WHERE container_id=?", b); err != nil {
		t.Fatal(err)
	}
	if owner, ok := rows[a]; !ok || owner != "" {
		t.Fatal(rows)
	}
	if err = db.Transaction(func(tx *sql.Tx) error { return platform.SetContainerOwner(tx, b, "alice") }); err != nil {
		t.Fatal("empty override ignored", err)
	}
}
