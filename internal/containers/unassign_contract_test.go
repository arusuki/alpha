package containers

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

// Use the same scan metadata in both formats. Only the presence of the index changes.
func TestScanOwnerConsistency(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		name := "file"
		if indexed {
			name = "indexed"
		}
		t.Run(name, func(t *testing.T) {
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
				return platform.InstallContainerOwnership(tx)
			})
			if err != nil {
				t.Fatal(err)
			}
			defer db.SQL.Close()
			a, b, job := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 32)
			_, err = db.SQL.Exec("INSERT INTO jobs(id,status,trigger,created_by,created_at,finished_at,config) VALUES(?,'completed','manual','admin',1,2,'{}')", job)
			if err != nil {
				t.Fatal(err)
			}
			data := `{"schema_version":6,"tree":{},"containers":[{"id":"` + a + `","name":"one","owner":"alice"},{"id":"` + b + `","name":"two","owner":""}]}`
			dir := filepath.Join(db.Directory, "results", job)
			if err = os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, "snapshot.json"), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if indexed {
				if _, err = db.SQL.Exec("INSERT INTO snapshot_records VALUES(?,1,'/srv',?)", job, data); err != nil {
					t.Fatal(err)
				}
			}
			// The newest scan must take precedence over an older indexed scan.
			if _, err = db.SQL.Exec(`INSERT INTO jobs(id,status,trigger,created_by,created_at,finished_at,config)
 VALUES('old','completed','manual','admin',0,0,'{}');
 INSERT INTO snapshot_records VALUES('old',1,'/', '{"schema_version":6,"containers":[{"id":"historical","owner":"alice"},{"id":"child","owner":"alice","rootless":true}]}')`); err != nil {
				t.Fatal(err)
			}
			if err = db.Transaction(func(tx *sql.Tx) error { return db.CheckContainerOwner(tx, a, "alice") }); err != nil {
				t.Fatal("stale indexed record consumed a slot", err)
			}
			err = db.Transaction(func(tx *sql.Tx) error { return db.SetContainerOwner(tx, b, "alice") })
			if e, ok := err.(*httpapi.Error); !ok || e.Status != 409 {
				t.Fatalf("duplicate assignment should conflict, got %v", err)
			}
			if err = db.Transaction(func(tx *sql.Tx) error { return UnassignOwner(db, tx, "alice") }); err != nil {
				t.Fatal(err)
			}
			rows, err := platform.ContainerOwners(db.SQL)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{a, "historical"} {
				if owner, ok := rows[id]; !ok || owner != "" {
					t.Errorf("missing empty override for %s", id)
				}
			}
			if _, ok := rows["child"]; ok {
				t.Error("rootless child received a primary override")
			}
			if err = db.Transaction(func(tx *sql.Tx) error { return db.SetContainerOwner(tx, b, "alice") }); err != nil {
				t.Fatal("empty override ignored", err)
			}
		})
	}
}
