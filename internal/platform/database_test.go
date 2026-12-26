package platform

import (
	"database/sql"
	"errors"
	"maps"
	"strings"
	"testing"
)

func TestAuditUsesCallersTransaction(t *testing.T) {
	db, err := OpenDatabase(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if err = db.Audit("user", "standalone", "before"); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("rollback")
	err = db.Transaction(func(tx *sql.Tx) error {
		if err := Audit(tx, "user", "pending", "during"); err != nil {
			return err
		}
		rows, err := Rows(tx.Query("SELECT action FROM audit ORDER BY id"))
		if err != nil || len(rows) != 2 || rows[1]["action"] != "pending" {
			t.Fatalf("audit inside transaction = %v, %v", rows, err)
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	rows, err := db.AuditRows()
	if err != nil || len(rows) != 1 || rows[0]["action"] != "standalone" {
		t.Fatalf("audit after rollback = %v, %v", rows, err)
	}
	if _, err = Rows(db.SQL.Query("SELECT invalid_column FROM audit")); err == nil {
		t.Fatal("ignored query error")
	}
}

func TestContainerInventoryIncludesUnmanagedOwnersAndClosesRows(t *testing.T) {
	db, err := OpenDatabase(t.TempDir(), InstallOwners)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	child := strings.Repeat("f", 64)
	_, err = db.SQL.Exec(`CREATE TABLE managed_containers(id TEXT, name TEXT);
 INSERT INTO owners VALUES('a','alice'),('b','bob'),('c','');
 INSERT INTO managed_containers VALUES('a','dev'),('c','idle');
 INSERT INTO rootless_container_owners VALUES(?,'a',1,'admin')`, child)
	if err != nil {
		t.Fatal(err)
	}
	owners, names, err := ContainerInventory(t.Context(), db.SQL)
	if err != nil {
		t.Fatal(err)
	}
	standalone, err := ContainerOwners(t.Context(), db.SQL)
	if err != nil || !maps.Equal(standalone, owners) ||
		!maps.Equal(owners, map[string]string{"a": "alice", "b": "bob", "c": "", child: "alice"}) ||
		!maps.Equal(names, map[string]string{"a": "dev", "c": "idle"}) {
		t.Fatal(owners, standalone, names, err)
	}
	if db.SQL.Stats().InUse != 0 {
		t.Fatal("query cursor still in use")
	}
}
