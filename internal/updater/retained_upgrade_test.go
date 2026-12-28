package updater

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"project-alpha/internal/nodecatalog"
	"project-alpha/internal/platform"
)

func migratedNodeToken(t *testing.T, db *platform.Database, id, original string) string {
	t.Helper()
	instance, err := db.CheckMode("control")
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.SQL.QueryRow("SELECT token FROM cluster_nodes WHERE id=?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	catalog := nodecatalog.Catalog{DB: db.SQL, Directory: db.Directory, InstanceID: instance}
	node, err := catalog.Get(id)
	if err != nil || node.Token != original || !strings.HasPrefix(stored, "v1:") || strings.Contains(stored, original) {
		t.Fatal("node token was not preserved under encryption", id, err)
	}
	return stored
}

func TestRetainedDatabaseUpgrades(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "alpha-updater")
	writeFile(t, binary, buildTarget(t))
	for _, entry := range []string{"--database-only", "_migrate"} {
		for _, role := range []string{"control", "worker", "registry"} {
			for _, version := range []int{49, 50} {
				for _, rollback := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%d/rollback=%v", entry, role, version, rollback), func(t *testing.T) {
						db := databaseAtVersion(t, role, version)
						if role == "control" {
							if _, err := db.SQL.Exec(`INSERT INTO member_invitations VALUES('kept-invite','code-hash','cipher','cohort',10,1,0,'admin',123);
INSERT INTO cluster_nodes VALUES('worker','kept-worker','http://worker','legacy-worker-token-before-migration',1,'worker','10.0.0.1');
INSERT INTO member_node_resources VALUES('kept-member','worker','ready','kept-container','workspace',2222,'',123,'create','');
INSERT INTO member_cli_sync VALUES('kept-member','worker','pending','',1,2);
INSERT INTO member_node_permissions VALUES('kept-member','{"all_nodes":true,"node_ids":[]}');INSERT INTO invitation_node_permissions VALUES('kept-invite','{"all_nodes":true,"node_ids":[]}');`); err != nil {
								t.Fatal(err)
							}
						}
						if rollback {
							if _, err := db.SQL.Exec(`CREATE TRIGGER fail_permissions BEFORE INSERT ON audit WHEN NEW.action='database.upgrade' BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
								t.Fatal(err)
							}
						}
						schema, err := platform.Rows(db.SQL.Query("SELECT type,name,sql FROM sqlite_master ORDER BY type,name"))
						if err != nil {
							t.Fatal(err)
						}
						before := map[string][]map[string]any{}
						for _, row := range schema {
							if row["type"] != "table" || row["name"] == "audit" || row["name"] == "sqlite_sequence" {
								continue
							}
							name := row["name"].(string)
							before[name], err = platform.Rows(db.SQL.Query(`SELECT * FROM "` + name + `"`))
							if err != nil {
								t.Fatal(err)
							}
						}
						err = runScheduledMigration(t, binary, entry, role, db)
						if rollback {
							if err == nil {
								t.Fatal("failed migration exited successfully")
							}
							assertVersion(t, db, version)
							after, e := platform.Rows(db.SQL.Query("SELECT type,name,sql FROM sqlite_master ORDER BY type,name"))
							if e != nil || !reflect.DeepEqual(schema, after) {
								t.Fatal("rollback changed schema", e)
							}
						} else {
							if err != nil {
								t.Fatal(err)
							}
							for _, node := range before["cluster_nodes"] {
								node["token"] = migratedNodeToken(t, db, node["id"].(string), node["token"].(string))
							}
							if err = runScheduledMigration(t, binary, entry, role, db); err != nil {
								t.Fatal("repeat", err)
							}
							assertVersion(t, db, platform.DatabaseVersion)
							checkLinkSchema(t, db, role)
							var count int
							if err = db.SQL.QueryRow("SELECT count(*) FROM sqlite_master WHERE name IN ('member_node_permissions','invitation_node_permissions')").Scan(&count); err != nil {
								t.Fatal(err)
							}
							if role == "control" {
								if count != 2 {
									t.Fatal("missing permissions schema")
								}
								for _, table := range []string{"member_node_permissions", "invitation_node_permissions"} {
									var raw string
									if err = db.SQL.QueryRow("SELECT permissions FROM " + table).Scan(&raw); err != nil || raw != `{"all_nodes":true,"node_ids":[]}` {
										t.Fatal("existing permission not preserved", raw, err)
									}
								}
							} else if count != 0 {
								t.Fatal("wrong role schema")
							}
						}
						if !rollback {
							checkArchivedRows(t, db, before)
						}
						for table, rows := range before {
							if !rollback && role == "worker" {
								table = archivedStorageTable(table)
							}
							after, e := platform.Rows(db.SQL.Query(`SELECT * FROM "` + table + `"`))
							if e != nil || !reflect.DeepEqual(rows, after) {
								t.Fatal("existing data changed", table, e)
							}
						}
					})
				}
			}
		}
	}
}

func databaseAtVersion(t *testing.T, role string, version int) *platform.Database {
	t.Helper()
	db := populatedOldDatabase(t, role)
	run := func(query string) {
		t.Helper()
		if _, err := db.SQL.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if role == "control" {
		run(`INSERT INTO members VALUES('kept-member','alice','{}','{}','[]','hash','cipher','existing-public-key','resource-hash','active','invite','invite-hash',123);
 INSERT INTO member_sessions VALUES('session-hash','kept-member',9999999999);
 INSERT INTO assistant_sessions VALUES('chat','user','title','{}','[]',1,2);
 INSERT INTO assistant_memories VALUES('user','[{"memory":"kept"}]',1);
 INSERT INTO agent_settings VALUES(1,'{"model":"kept","provider":"openai"}','cipher',13);
 INSERT INTO agent_cleanups VALUES('cleanup',1,'ready','',1790101330.011263,1790109143.6007156);
 INSERT INTO agent_cleanup_entries VALUES('entry','cleanup','/home/test',1,'summary','detail','pending','');
 INSERT INTO member_assistant_sessions VALUES('chat','kept-member','title','{}','[]',1,2);
 INSERT INTO member_assistant_memories VALUES('kept-member','[]',2)`)
	}
	if role == "worker" {
		run(`UPDATE settings SET analysis_user_id='owner',value=json_set(value,'$.auto_agent_analyze',json('true'));
 UPDATE jobs SET analysis_user_id='owner',analysis_status='pending',analysis_error='kept';
 INSERT INTO snapshot_records VALUES('kept-scan',3,'/kept','{}');
 INSERT INTO snapshot_changes VALUES('kept-scan','/kept',3);
 INSERT INTO member_cli_configs VALUES('alice','member','https://example.test','/bin/test');
 INSERT INTO container_cli_installs VALUES('kept-container','/bin/test','/tmp/kept')`)
		if version == 50 {
			run(fixtureSQL(t, "agent"))
			run(`DROP INDEX idx_agent_scheduled;
 ALTER TABLE agent_sessions DROP COLUMN scheduled_job_id;
 CREATE TRIGGER agent_record_delete_guard BEFORE DELETE ON jobs
 WHEN EXISTS (SELECT 1 FROM agent_sessions WHERE snapshot_id=OLD.id) BEGIN SELECT RAISE(ABORT,'busy'); END;
 CREATE TRIGGER agent_record_deleted AFTER DELETE ON jobs BEGIN UPDATE agent_sessions SET snapshot_id=NULL WHERE snapshot_id=OLD.id; END;
 INSERT INTO agent_settings VALUES(1,'{}','cipher',3);
 INSERT INTO agent_sessions(id,user_id,title,status,created_at,updated_at,provider,model) VALUES('old','user','test','completed',123,456,'provider','model');`)
		}
	}
	if version >= 50 && role == "worker" {
		raw, e := os.ReadFile("testdata/v0.9.0-rc1/interconnect_worker.sql")
		if e != nil {
			t.Fatal(e)
		}
		run(string(raw))
	} else if version >= 50 {
		if err := db.Transaction(func(tx *sql.Tx) error { return platform.InstallInterconnect(tx, role) }); err != nil {
			t.Fatal(err)
		}
	}
	run(fmt.Sprintf("PRAGMA user_version=%d", version))
	return db
}

func checkArchivedRows(t *testing.T, db *platform.Database, before map[string][]map[string]any) {
	t.Helper()
	for name, rows := range before {
		scan := name == "settings" || name == "jobs"
		if !scan && name != "snapshot_changes" && !strings.HasPrefix(name, "agent_") && !strings.Contains(name, "assistant_") && !strings.Contains(name, "_cli_") {
			continue
		}
		archived, err := platform.Rows(db.SQL.Query("SELECT data FROM migration_archive WHERE source=?", name))
		if err != nil || len(archived) != len(rows) {
			t.Fatalf("%s archive rows %d want %d: %v", name, len(archived), len(rows), err)
		}
		for i, row := range rows {
			var recovered map[string]any
			if err := json.Unmarshal([]byte(archived[i]["data"].(string)), &recovered); err != nil {
				t.Fatal(err)
			}
			config := "config"
			if name == "settings" {
				config = "value"
			}
			for key, old := range row {
				if scan && key != config && key != "id" && !strings.HasPrefix(key, "analysis_") {
					continue
				}
				a, _ := json.Marshal(old)
				b, _ := json.Marshal(recovered[key])
				if string(a) != string(b) {
					t.Fatalf("lost %s.%s", name, key)
				}
				if strings.HasPrefix(key, "analysis_") {
					delete(row, key)
				}
			}
			if scan {
				var clean string
				if err := db.SQL.QueryRow("SELECT json_remove(?,'$.auto_agent_analyze')", row[config]).Scan(&clean); err != nil {
					t.Fatal(err)
				}
				row[config] = clean
			}
		}
		if scan {
			continue
		}
		var count int
		if err := db.SQL.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", name).Scan(&count); err != nil || count != 0 {
			t.Fatal(name, count, err)
		}
		delete(before, name)
	}
}

func archivedStorageTable(name string) string {
	switch name {
	case "jobs", "settings":
		return "archived_scan_" + name
	case "snapshot_nodes", "snapshot_records":
		return "archived_" + name
	}
	return name
}

func TestOwnerMigrationPreservesClaimsAndRejectsConflicts(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "alpha-updater")
	writeFile(t, binary, buildTarget(t))
	for _, entry := range []string{"--database-only", "_migrate"} {
		for _, conflict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/conflict=%t", entry, conflict), func(t *testing.T) {
				db := databaseAtVersion(t, "worker", 50)
				if _, err := db.SQL.Exec("UPDATE managed_containers SET spec=json_set(spec,'$.network','bridge');INSERT INTO link_claims VALUES('kept-container');INSERT INTO owners VALUES('extra','bob')"); err != nil {
					t.Fatal(err)
				}
				if conflict {
					if _, err := db.SQL.Exec("DROP TRIGGER sync_overlay_update;DELETE FROM node_service_mounts;UPDATE owners SET owner='carol' WHERE container_id='kept-container'"); err != nil {
						t.Fatal(err)
					}
				}
				err := runScheduledMigration(t, binary, entry, "worker", db)
				if conflict {
					if err == nil || !strings.Contains(err.Error(), "归属不一致") {
						t.Fatalf("expected explicit ownership conflict, got %v", err)
					}
					assertVersion(t, db, 50)
					var original, assigned string
					if err = db.SQL.QueryRow("SELECT m.owner,o.owner FROM managed_containers m JOIN owners o ON o.container_id=m.id").Scan(&original, &assigned); err != nil || original != "alice" || assigned != "carol" {
						t.Fatal(original, assigned, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				var stored int
				if err = db.SQL.QueryRow("SELECT count(*) FROM pragma_table_info('container_records') WHERE name='owner'").Scan(&stored); err != nil || stored != 0 {
					t.Fatal("owner still mirrored", stored, err)
				}
				var target string
				if err = db.SQL.QueryRow(`SELECT "table" FROM pragma_foreign_key_list('link_claims')`).Scan(&target); err != nil || target != "container_records" {
					t.Fatal(target, err)
				}
				if _, err = db.SQL.Exec("DELETE FROM node_service_mounts"); err != nil {
					t.Fatal(err)
				}
				const change = "UPDATE owners SET owner='carol' WHERE container_id='kept-container'"
				if _, err = db.SQL.Exec(change); err == nil || !strings.Contains(err.Error(), "互联") {
					t.Fatal("active link lost its owner guard", err)
				}
				if _, err = db.SQL.Exec("DELETE FROM link_claims;" + change); err != nil {
					t.Fatal(err)
				}
				identity, err := platform.ReadLinkIdentity(db.SQL, "kept-container")
				if err != nil || identity.Owner != "carol" || identity.Fingerprint != "kept-fingerprint" {
					t.Fatal(identity, err)
				}
				if owner, e := db.ContainerOwner("extra", ""); e != nil || owner != "bob" {
					t.Fatal(owner, e)
				}
			})
		}
	}
}
