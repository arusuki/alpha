package app

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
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
	id := strings.Repeat("a", 64)
	path := t.TempDir()
	t.Setenv("PATH", path)
	t.Setenv("DOCKER_HOST", "tcp://unwanted:2375")
	t.Setenv("DOCKER_CONTEXT", "unwanted")
	if err := db.Transaction(func(tx *sql.Tx) error {
		return platform.SetContainerSettings(tx, `{"endpoint":"unix:///test.sock"}`)
	}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "docker"), []byte("#!/bin/sh\n[ -z \"$DOCKER_HOST$DOCKER_CONTEXT\" ] && [ \"$1 $2 $3\" = '--host unix:///test.sock ps' ] || exit 2\necho '"+id+" live-name running'\necho 'ops ops running internal'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SQL.Exec("INSERT INTO owners VALUES(?,'alice'); INSERT INTO container_records VALUES(?,'unix:///test.sock','daemon','train','{}','fp','adopt','',1,0)", id, id); err != nil {
		t.Fatal(err)
	}
	inv, err := inventory(t.Context(), db)
	if err != nil || inv.DockerError != "" || len(inv.Containers) != 1 || inv.Containers[0].Name != "live-name" || inv.Containers[0].Owner != "alice" || !inv.Containers[0].Managed || inv.Containers[0].State != "running" || len(inv.Filesystems) == 0 || inv.ObservedAt == "" {
		t.Fatal(inv, err)
	}
	for _, fs := range inv.Filesystems {
		if fs.Available == nil || fs.Total == nil || fs.Used == nil || *fs.Used > *fs.Total || *fs.Available > *fs.Total-*fs.Used {
			t.Fatal("missing or invalid filesystem capacity", fs)
		}
	}
	mustWrite(t, filepath.Join(path, "docker"), []byte("#!/bin/sh\necho 'truncated train running'\n"))
	inv, err = inventory(t.Context(), db)
	if err != nil || inv.DockerError == "" || len(inv.Containers) != 1 || inv.Containers[0].Name != "train" || inv.Containers[0].Owner != "alice" {
		t.Fatal("incomplete inventory", inv, err)
	}
	t.Setenv("PATH", t.TempDir())
	inv, err = inventory(t.Context(), db)
	if err != nil || inv.DockerError != platform.MissingDockerCLI || len(inv.Containers) != 1 || inv.Containers[0].Owner != "alice" {
		t.Fatal("missing Docker CLI", inv, err)
	}
}

func TestUnassignPreservesOtherOwnerOverrides(t *testing.T) {
	db, err := platform.OpenDatabase(t.TempDir(), Initialize)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if _, err = db.SQL.Exec("INSERT INTO owners VALUES('reassigned','alice'); INSERT INTO container_records VALUES('reassigned','unix:///test.sock','daemon','reassigned','{}','fingerprint','create','',1,3)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.SQL.Exec("UPDATE owners SET owner='bob' WHERE container_id='reassigned'"); err != nil {
		t.Fatal(err)
	}
	if err = db.Transaction(func(tx *sql.Tx) error { return platform.ClearContainerOwner(tx, "alice") }); err != nil {
		t.Fatal(err)
	}
	var owner string

	if err = db.SQL.QueryRow("SELECT owner FROM owners WHERE container_id='reassigned'").Scan(&owner); err != nil || owner != "bob" {
		t.Fatalf("other ownership %q %v", owner, err)
	}
}
