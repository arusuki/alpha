package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"project-alpha/internal/cluster"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
	"project-alpha/internal/registry"
)

// The v53 worker still stored a second owner on managed_containers.
// Reuse the historical definitions rather than writing to today's read-only view.
func workerBeforeOwnershipMerge(tx *sql.Tx) error {
	if err := platform.InstallOwners(tx); err != nil {
		return err
	}
	for _, module := range []string{
		"v0.8.5/mihomo", "v0.8.5/containers", "v0.8.5/container_ownership", "v0.8.5/node_service_settings",
		"v0.8.5/node_services", "v0.8.5/gpu", "v0.9.0-rc1/interconnect_worker",
	} {
		data, err := os.ReadFile(filepath.Join("../../internal/updater/testdata", module+".sql"))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(data)); err != nil {
			return fmt.Errorf("%s: %w", module, err)
		}
	}
	return platform.InitializeIdentity(tx, "worker")
}

// Exercise the actual binary, including the inherited-lock release entry point.
func TestDatabaseUpgradeCommand(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "alpha-updater")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build updater: %v\n%s", err, output)
	}
	help, err := exec.Command(binary, "--help").CombinedOutput()
	if err != nil || !strings.Contains(string(help), fmt.Sprintf("目标数据库版本：%d", platform.DatabaseVersion)) {
		t.Fatalf("help schema: %v\n%s", err, help)
	}
	const oldest = 49
	type upgradeCase struct {
		role       string
		initialize func(*sql.Tx) error
		version    int
		downgrade  string
		tables     []string
		conflict   bool
	}
	const reject = "CREATE TRIGGER reject_upgrade BEFORE INSERT ON audit WHEN NEW.action='database.upgrade' BEGIN SELECT RAISE(ABORT,'injected audit failure'); END"
	roles := []upgradeCase{
		{role: "control", initialize: cluster.Initialize, tables: []string{"members", "member_invitations"}},
		{role: "worker", initialize: workerBeforeOwnershipMerge, tables: []string{"managed_containers", "owners", "member_container_slots", "rootless_container_owners"}},
		{role: "registry", initialize: registry.Initialize, tables: []string{"registry_control", "registry_sessions"}},
	}
	var cases []upgradeCase
	for _, role := range roles {
		for _, version := range []int{oldest, 50, 51, 52, 53} {
			tc := role
			tc.version = version
			if tc.role == "worker" && version >= 50 {
				tc.tables = append(tc.tables, "link_claims")
			}
			cases = append(cases, tc)
			tc.conflict, tc.downgrade = true, reject
			tc.tables = append(tc.tables, "mihomo_runtime")
			cases = append(cases, tc)
		}
		// Rejected markers need ordinary data, not retired schema fixtures.
		for _, version := range []int{1, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, platform.DatabaseVersion + 1} {
			cases = append(cases, upgradeCase{role: role.role, initialize: role.initialize, version: version, conflict: true})
		}
	}
	for _, entry := range []string{"--database-only", "_migrate"} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/%s/v%d/conflict=%t", entry, tc.role, tc.version, tc.conflict), func(t *testing.T) {
				db, err := platform.OpenDatabase(t.TempDir(), tc.initialize)
				if err != nil {
					t.Fatal(err)
				}
				defer db.SQL.Close()
				switch tc.role {
				case "control":
					store := &members.Store{Database: db}
					invite, err := store.CreateInvitation("upgrade", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
					if err != nil {
						t.Fatal(err)
					}
					key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
					_, err = store.RegisterWith(members.Registration{Username: "alice", Password: "Member-password-123", SSHKey: key, InvitationCode: invite.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}}, nil)
					if err != nil {
						t.Fatal(err)
					}
				case "worker":
					_, err = db.SQL.Exec(`INSERT INTO managed_containers VALUES(?,'unix:///test.sock','daemon','training','alice','{"port":2222}','fingerprint','create','',1,123);
INSERT INTO member_container_slots(member_id,username,plan,deleted) VALUES('member','alice','{}',0);
INSERT INTO rootless_container_owners VALUES(?,?,1,'admin');
INSERT INTO link_claims SELECT id FROM managed_containers`, strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("a", 64))
				case "registry":
					_, err = db.SQL.Exec(`INSERT INTO registry_control VALUES(1,'control');
INSERT INTO registry_sessions VALUES('token','invitation','csrf','resource','{}','pending-registration',0,1234567890)`)
				}
				if err != nil {
					t.Fatal(err)
				}
				if tc.role == "worker" && tc.version >= oldest && tc.version <= 52 {
					schema, e := os.ReadFile("testdata/storage-v52.sql")
					if e != nil {
						t.Fatal(e)
					}
					if _, err = db.SQL.Exec(string(schema)); err != nil {
						t.Fatal(err)
					}
					_, err = db.SQL.Exec(`UPDATE settings SET value=json_set(value,'$.interval_minutes',30,'$.schedule_mode','interval'),schedule_last_run=100;
INSERT INTO jobs(id,status,trigger,created_by,created_at,finished_at,config) VALUES('saved-scan','completed','scheduled','scheduler',100,200,'{}');
INSERT INTO snapshot_records VALUES('saved-scan',1,'/','{"revision":1,"directory_analyses":{"/kept":{"files":5}}}');
INSERT INTO snapshot_nodes VALUES('saved-scan','/kept','/',0,'{"allocated":9}',NULL);
`)
					if err == nil && tc.version < 52 {
						_, err = db.SQL.Exec(`DROP INDEX idx_directory_job;
CREATE TABLE snapshot_changes (job_id TEXT NOT NULL REFERENCES snapshot_records(job_id) ON DELETE CASCADE,path TEXT NOT NULL,revision INTEGER NOT NULL,PRIMARY KEY(job_id,path));
CREATE INDEX idx_snapshot_changes_revision ON snapshot_changes(job_id,revision);
INSERT INTO snapshot_changes VALUES('saved-scan','/kept',1);`)
					}
					if err != nil {
						t.Fatal(err)
					}
				}

				if tc.version >= oldest && tc.version < 50 {
					schema := map[string]string{"control": "DROP TRIGGER link_guard_node_ip; DROP TRIGGER link_guard_node_delete; DROP TABLE link_endpoints; DROP TABLE link_nodes; DROP TABLE link_connections; DROP TABLE link_settings", "worker": "DROP TRIGGER link_guard_owner; DROP TRIGGER link_guard_release; DROP TABLE link_claims; DROP TABLE link_operations; DROP TABLE link_local"}[tc.role]
					if schema != "" {
						if _, err = db.SQL.Exec(schema); err != nil {
							t.Fatal(err)
						}
					}
				}
				if tc.version >= oldest && tc.version <= 50 {
					switch tc.role {
					case "worker":
						_, err = db.SQL.Exec(`DROP TABLE migration_archive;
                        ALTER TABLE settings ADD COLUMN analysis_user_id TEXT NOT NULL DEFAULT '';
                        ALTER TABLE jobs ADD COLUMN analysis_user_id TEXT NOT NULL DEFAULT '';
                        ALTER TABLE jobs ADD COLUMN analysis_status TEXT NOT NULL DEFAULT '';
                        ALTER TABLE jobs ADD COLUMN analysis_error TEXT NOT NULL DEFAULT '';`)
					default:
						_, err = db.SQL.Exec("DROP TABLE migration_archive")
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if tc.downgrade != "" {
					if _, err = db.SQL.Exec(tc.downgrade); err != nil {
						t.Fatal(err)
					}
				}
				if _, err = db.SQL.Exec(fmt.Sprintf("PRAGMA user_version=%d", tc.version)); err != nil {
					t.Fatal(err)
				}
				read := func(query string) []map[string]any {
					t.Helper()
					rows, err := platform.Rows(db.SQL.Query(query))
					if err != nil {
						t.Fatal(err)
					}
					return rows
				}
				tables := append([]string{"service_identity"}, tc.tables...)
				unsupported := tc.version < oldest || tc.version > platform.DatabaseVersion
				if unsupported {
					for _, row := range read("SELECT name FROM sqlite_master WHERE type='table'") {
						tables = append(tables, row["name"].(string))
					}
				}
				if tc.role == "worker" && !unsupported && tc.version <= 52 {
					tables = append(tables, "jobs", "snapshot_records", "snapshot_nodes")
					if tc.conflict && tc.version < 52 {
						tables = append(tables, "snapshot_changes")
					}
				}
				before := make(map[string][]map[string]any)
				for _, table := range tables {
					before[table] = read("SELECT * FROM " + table + " ORDER BY 1")
					if table == "snapshot_records" && !tc.conflict && tc.version < 52 {
						before[table][0]["metadata"] = `{"revision":1}`
					}
					if table == "jobs" && !tc.conflict {
						for _, job := range before[table] {
							delete(job, "analysis_user_id")
							delete(job, "analysis_status")
							delete(job, "analysis_error")
						}
					}
				}
				const schemaQuery = "SELECT type,name,sql FROM sqlite_master ORDER BY type,name"
				oldSchema := read(schemaQuery)
				oldAudit := read("SELECT * FROM audit ORDER BY id")
				args := []string{"--database-only", "--data-dir", db.Directory}
				var files []*os.File
				if entry == "_migrate" {
					lock, err := db.LockService()
					if err != nil {
						t.Fatal(err)
					}
					defer lock.Close()
					files = []*os.File{lock}
					args = []string{"_migrate", tc.role, db.Directory}
				}
				for range 2 {
					cmd := exec.Command(binary, args...)
					cmd.ExtraFiles = files
					output, err := cmd.CombinedOutput()
					if tc.conflict {
						if unsupported && !strings.Contains(string(output), "unsupported database version") {
							t.Fatalf("expected explicit unsupported-version error: %v\n%s", err, output)
						}
						if err == nil || !strings.Contains(string(output), "existing data preserved") {
							t.Fatalf("expected explicit migration failure: %v\n%s", err, output)
						}
					} else if err != nil {
						t.Fatalf("upgrade command: %v\n%s", err, output)
					}
				}
				wantVersion := platform.DatabaseVersion
				if tc.conflict {
					wantVersion = tc.version
					if !reflect.DeepEqual(oldSchema, read(schemaQuery)) || !reflect.DeepEqual(oldAudit, read("SELECT * FROM audit ORDER BY id")) {
						t.Fatal("failed migration changed schema or audit")
					}
				}
				var version int
				if err = db.SQL.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != wantVersion {
					t.Fatalf("schema %d, want %d: %v", version, wantVersion, err)
				}
				for _, table := range tables {
					name := table
					if tc.role == "worker" && !tc.conflict {
						switch table {
						case "jobs":
							name = "archived_scan_jobs"
						case "snapshot_records", "snapshot_nodes":
							name = "archived_" + table
						}
					}
					if !reflect.DeepEqual(before[table], read("SELECT * FROM "+name+" ORDER BY 1")) {
						t.Fatalf("migration changed existing %s data", table)
					}
				}
				if !tc.conflict {
					if tc.role == "worker" {
						if len(read("PRAGMA foreign_key_check")) != 0 ||
							len(read("SELECT id FROM container_records WHERE name='training'")) != 1 ||
							len(read("SELECT 1 FROM sqlite_master WHERE type='view' AND name='managed_containers'")) != 1 {
							t.Fatal("invalid ownership projection or foreign key after upgrade")
						}
					}
					if tc.role == "worker" && tc.version <= 52 {
						if len(read("SELECT name FROM sqlite_master WHERE name IN ('snapshot_changes','idx_snapshot_changes_revision')")) != 0 ||
							len(read("SELECT name FROM sqlite_master WHERE name IN ('jobs','snapshot_nodes','snapshot_records','settings')")) != 0 ||
							tc.version < 52 && (len(read("SELECT data FROM migration_archive WHERE source='snapshot_changes' AND json_extract(data,'$.path')='/kept' AND json_extract(data,'$.revision')=1")) != 1 ||
								len(read("SELECT data FROM migration_archive WHERE source='directory_analyses' AND json_extract(data,'$.directory_analyses./kept.files')=5")) != 1) {
							t.Fatal("missing storage archive or wrong schema after migration")
						}
						var raw string
						var cursor float64
						if err := db.SQL.QueryRow("SELECT value,schedule_last_run FROM archived_scan_settings WHERE id=1").Scan(&raw, &cursor); err != nil {
							t.Fatal(err)
						}
						var config map[string]any
						if err := json.Unmarshal([]byte(raw), &config); err != nil {
							t.Fatal(err)
						}
						if config["schedule_mode"] != "interval" || config["interval_minutes"] != float64(30) || config["retain_records"] != float64(0) || cursor != 100 {
							t.Fatalf("lost scheduling config: %s / %v", raw, cursor)
						}
					}
					if len(read("SELECT * FROM audit WHERE action='database.upgrade'")) != 1 {
						t.Fatal("repeat upgrade was not a no-op")
					}
					if entry == "--database-only" {
						backups, err := filepath.Glob(filepath.Join(db.Directory, "platform.sqlite3.backup-*"))
						if err != nil || len(backups) != 1 {
							t.Fatalf("expected one backup: %v %v", backups, err)
						}
					}
				}
			})
		}
	}
}
