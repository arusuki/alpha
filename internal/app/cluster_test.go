package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/containers"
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
	id := strings.Repeat("a", 64)
	path := t.TempDir()
	t.Setenv("PATH", path)
	if err = os.WriteFile(filepath.Join(path, "docker"), []byte("#!/bin/sh\necho '"+id+" live-name running'\necho 'ops ops running internal'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SQL.Exec("INSERT INTO managed_containers VALUES(?,'unix:///test.sock','daemon','train','alice','{}','fp','adopt','',1,0)", id); err != nil {
		t.Fatal(err)
	}
	inv, err := inventory(t.Context(), db)
	if err != nil || inv.DockerError != "" || len(inv.Containers) != 1 || inv.Containers[0].Name != "live-name" || inv.Containers[0].Owner != "alice" || !inv.Containers[0].Managed || inv.Containers[0].State != "running" || len(inv.Filesystems) == 0 || inv.ObservedAt == "" {
		t.Fatal(inv, err)
	}
	mustWrite(t, filepath.Join(path, "docker"), []byte("#!/bin/sh\necho 'truncated train running'\n"))
	inv, err = inventory(t.Context(), db)
	if err != nil || inv.DockerError == "" || len(inv.Containers) != 1 || inv.Containers[0].Name != "train" || inv.Containers[0].Owner != "alice" {
		t.Fatal("incomplete inventory", inv, err)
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
	if err = db.Transaction(func(tx *sql.Tx) error { return containers.UnassignOwner(tx, "alice") }); err != nil {
		t.Fatal(err)
	}
	var owner string

	if err = db.SQL.QueryRow("SELECT owner FROM owners WHERE container_id='reassigned'").Scan(&owner); err != nil || owner != "bob" {
		t.Fatalf("other ownership %q %v", owner, err)
	}
}
