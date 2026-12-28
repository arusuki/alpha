package platform

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/nodecatalog"
)

// Build each starting schema from the retained release fixture, including
// worker changes to tables and views that the control schema never had.
func legacyNodeDatabase(t *testing.T, role string, version int) *Database {
	t.Helper()
	dir := t.TempDir()
	raw, err := connectDatabase(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	db := &Database{SQL: raw, Directory: dir}
	modules := []string{"platform"}
	switch role {
	case "control":
		modules = append(modules, "members", "cluster")
	case "worker":
		modules = append(modules, "storage", "containers", "container_ownership", "gpu", "node_service_settings", "node_services", "rootless_owners", "chat_cli_worker")
	case "registry":
		modules = append(modules, "registry")
	}
	for _, m := range modules {
		data, err := os.ReadFile("../updater/testdata/v0.8.5/" + m + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(string(data)); err != nil {
			t.Fatal(m, err)
		}
	}
	if _, err := raw.Exec("INSERT INTO service_identity VALUES(1,?,'persistent-instance')", role); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *sql.Tx) error {
		for _, step := range databaseUpgrades {
			if step.From >= version {
				break
			}
			if err := step.apply(tx, dir, role, "persistent-instance"); err != nil {
				return err
			}
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", version))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if role == "control" {
		if _, err := raw.Exec(`INSERT INTO cluster_nodes VALUES
 ('w','worker','http://worker','v1:plaintext-worker',1,'worker','10.0.0.1'),
 ('r','registry','https://registry','plaintext-registry',2,'registry','');
 INSERT INTO members VALUES('member','alice','{}','{}','[]','hash','cipher','public-key','resource-hash','active','invite','invite-hash',123);
 INSERT INTO member_node_resources VALUES('member','w','ready','container','name',2222,'',123,'create','');
 INSERT INTO member_key_sync VALUES('member','w','pending','');
 INSERT INTO member_node_permissions VALUES('member','{"all_nodes":false,"node_ids":["w"]}');`); err != nil {
			t.Fatal(err)
		}
		if version >= 50 {
			if _, err := raw.Exec(`INSERT INTO link_nodes(node,subnet,desired) VALUES('w','10.240.0.0/24',1);
 INSERT INTO link_endpoints(node,container,ip,name,owner) VALUES('w','container','10.240.0.2','name','alice');`); err != nil {
				t.Fatal(err)
			}
		}
	}
	return db
}

func nodeTokens(t *testing.T, db *Database) [2]string {
	t.Helper()
	var tokens [2]string
	if err := db.SQL.QueryRow("SELECT w.token,r.token FROM cluster_nodes w,cluster_nodes r WHERE w.id='w' AND r.id='r'").Scan(&tokens[0], &tokens[1]); err != nil {
		t.Fatal(err)
	}
	return tokens
}

func TestNodeTokensUpgrade(t *testing.T) {
	for _, role := range []string{"control", "worker", "registry"} {
		for from := 49; from <= 54; from++ {
			t.Run(fmt.Sprintf("%s/%d", role, from), func(t *testing.T) {
				db := legacyNodeDatabase(t, role, from)
				var previous [2]string
				for attempt := 0; attempt < 2; attempt++ {
					if err := (DatabaseTarget{Role: role}).Upgrade(db.Directory, nil, nil); err != nil {
						t.Fatal(err)
					}
					if v, r, err := db.DatabaseState(); err != nil || v != DatabaseVersion || r != role {
						t.Fatal(v, r, err)
					}
					id, err := db.CheckMode(role)
					if err != nil || id != "persistent-instance" {
						t.Fatal("identity changed", err)
					}
					if err := db.SQL.QueryRow("PRAGMA foreign_key_check").Scan(); err != sql.ErrNoRows {
						t.Fatal("foreign key violation", err)
					}
					if role != "control" {
						if _, err := os.Lstat(filepath.Join(db.Directory, "cluster-nodes.key")); !errors.Is(err, os.ErrNotExist) {
							t.Fatal("unexpected key", err)
						}
						continue
					}
					tokens := nodeTokens(t, db)
					c := nodecatalog.Catalog{DB: db.SQL, Directory: db.Directory, InstanceID: id}
					for i, nodeID := range []string{"w", "r"} {
						n, err := c.Get(nodeID)
						want := []string{"v1:plaintext-worker", "plaintext-registry"}[i]
						if err != nil || n.Token != want || !strings.HasPrefix(tokens[i], "v1:") || strings.Contains(tokens[i], want) {
							t.Fatal(nodeID, err)
						}
					}
					if attempt > 0 && tokens != previous {
						t.Fatal("repeated upgrade changed credentials")
					}
					previous = tokens
				}
				var audits int
				if err := db.SQL.QueryRow("SELECT count(*) FROM audit WHERE action='database.upgrade'").Scan(&audits); err != nil || audits != 1 {
					t.Fatal("audit", audits, err)
				}
				if role == "control" {
					var ok bool
					if err := db.SQL.QueryRow(`SELECT EXISTS (SELECT 1 FROM member_node_resources r JOIN member_key_sync k USING(member_id,node_id)
 JOIN member_node_permissions p USING(member_id) JOIN cluster_nodes n ON n.id=r.node_id
 WHERE r.container_id='container' AND k.state='pending' AND n.internal_ip='10.0.0.1' AND json_extract(p.permissions,'$.node_ids[0]')=n.id)`).Scan(&ok); err != nil || !ok {
						t.Fatal("member records", err)
					}
					if from >= 50 {
						if err := db.SQL.QueryRow("SELECT EXISTS (SELECT 1 FROM link_nodes n JOIN link_endpoints e USING(node) WHERE n.node='w' AND e.ip='10.240.0.2')").Scan(&ok); err != nil || !ok {
							t.Fatal("link records", err)
						}
					}
				}
			})
		}
	}
}

func TestNodeTokenMigrationRollback(t *testing.T) {
	for _, fault := range []string{"permissions", "corrupt", "beforeCommit", "tooOld", "tooNew"} {
		t.Run(fault, func(t *testing.T) {
			db := legacyNodeDatabase(t, "control", 54)
			path := filepath.Join(db.Directory, "cluster-nodes.key")
			version := 54
			var hook func() error
			switch fault {
			case "permissions", "corrupt":
				size := 32
				if fault == "corrupt" {
					size = 10
				}
				if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
					t.Fatal(err)
				}
				if fault == "permissions" {
					if err := os.Chmod(path, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			case "beforeCommit":
				hook = func() error { return errors.New("deployment failed") }
			case "tooOld", "tooNew":
				version = 48
				if fault == "tooNew" {
					version = DatabaseVersion + 1
				}
				if _, err := db.SQL.Exec(fmt.Sprintf("PRAGMA user_version=%d", version)); err != nil {
					t.Fatal(err)
				}
			}
			before := nodeTokens(t, db)
			err := (DatabaseTarget{Role: "control"}).Upgrade(db.Directory, nil, hook)
			if err == nil {
				t.Fatal("accepted invalid upgrade")
			}
			if v, _, err := db.DatabaseIdentity(); err != nil || v != version || nodeTokens(t, db) != before {
				t.Fatal("partial migration", v, err)
			}
			if version != 54 {
				if !strings.Contains(err.Error(), "unsupported database version") {
					t.Fatal(err)
				}
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unexpected key", err)
				}
			}
			if hook != nil {
				key, err := os.ReadFile(path)
				if err != nil || len(key) != 32 {
					t.Fatal("missing retained key", err)
				}
				if err := (DatabaseTarget{Role: "control"}).Upgrade(db.Directory, nil, nil); err != nil {
					t.Fatal(err)
				}
				if next, err := os.ReadFile(path); err != nil || !bytes.Equal(key, next) || nodeTokens(t, db) == before {
					t.Fatal("retry did not reuse key", err)
				}
			}
		})
	}
}
