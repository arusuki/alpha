package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"project-alpha/internal/platform"
)

func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInventoryUsesLiveDockerAndCurrentOwner(t *testing.T) {
	db, err := platform.OpenDatabase(t.TempDir(), Initialize)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	path := t.TempDir()
	t.Setenv("PATH", path)
	if err = os.WriteFile(filepath.Join(path, "docker"), []byte("#!/bin/sh\necho 'abc train running'\necho 'ops ops running internal'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SQL.Exec("INSERT INTO managed_containers VALUES('abc','unix:///test.sock','daemon','train','alice','{}','fp','adopt','',1,0)"); err != nil {
		t.Fatal(err)
	}
	inv, err := inventory(db)
	if err != nil || inv.DockerError != "" || len(inv.Containers) != 1 || inv.Containers[0].Owner != "alice" || !inv.Containers[0].Managed || inv.Containers[0].State != "running" || len(inv.Filesystems) == 0 || inv.ObservedAt == "" {
		t.Fatal(inv, err)
	}
}

func TestUnassignPreservesOtherOwnerOverrides(t *testing.T) {
	db, err := platform.OpenDatabase(t.TempDir(), Initialize)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if _, err = db.SQL.Exec("INSERT INTO managed_containers VALUES('reassigned','unix:///test.sock','daemon','reassigned','alice','{}','fingerprint','create','',1,3)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SQL.Exec("INSERT INTO owners VALUES('reassigned','bob') ON CONFLICT(container_id) DO UPDATE SET owner=excluded.owner"); err != nil {
		t.Fatal(err)
	}
	h := newContainerHandler(db)
	if err = db.Transaction(func(tx *sql.Tx) error { return h.UnassignOwner(tx, "alice") }); err != nil {
		t.Fatal(err)
	}
	var owner string

	if err = db.SQL.QueryRow("SELECT owner FROM owners WHERE container_id='reassigned'").Scan(&owner); err != nil || owner != "bob" {
		t.Fatalf("other ownership %q %v", owner, err)
	}
}
