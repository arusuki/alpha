package platform

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"project-alpha/internal/nodecatalog"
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

func TestStartupChecksServiceLockBeforeWriteTransaction(t *testing.T) {
	dir := t.TempDir()
	db, err := CreateDatabase(dir, func(tx *sql.Tx) error {
		if err := nodecatalog.Initialize(tx); err != nil {
			return err
		}
		return InitializeIdentity(tx, "control")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if _, err = db.SQL.Exec(fmt.Sprintf("PRAGMA user_version=%d", DatabaseVersion-1)); err != nil {
		t.Fatal(err)
	}
	if other, err := CreateDatabase(dir, nil); !errors.Is(err, os.ErrExist) {
		t.Fatal("existing database opened for initialization", other, err)
	}
	lock, err := db.LockService()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	writer, err := db.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	result := make(chan error, 1)
	go func() {
		result <- (DatabaseTarget{Role: "control"}).PrepareStartup(dir)
	}()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "service to be stopped") {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup waited on a busy SQLite writer before trying the service lock")
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if v, _, err := db.DatabaseState(); err != nil || v != DatabaseVersion-1 {
		t.Fatal(v, err)
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err = (DatabaseTarget{Role: "worker"}).Upgrade(dir, nil, nil); err == nil || !strings.Contains(err.Error(), "belongs to control") {
		t.Fatal(err)
	}
	if err = (DatabaseTarget{Role: "control"}).PrepareStartup(dir); err != nil {
		t.Fatal(err)
	}
	upgraded, err := OpenDatabase(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.SQL.Close()
	if v, role, err := upgraded.DatabaseState(); err != nil || v != DatabaseVersion || role != "control" {
		t.Fatal(v, role, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "cluster-nodes.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty control created a node key", err)
	}
	running, err := upgraded.LockService()
	if err != nil {
		t.Fatal("startup retained the migration lock", err)
	}
	running.Close()
}
