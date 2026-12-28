package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/cluster"
	"project-alpha/internal/containers"
	"project-alpha/internal/gpu"
	"project-alpha/internal/members"
	"project-alpha/internal/mihomo"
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

func workerAfterOwnershipMerge(tx *sql.Tx) error {
	for _, install := range []func(*sql.Tx) error{mihomo.Initialize, gpu.Initialize, containers.Initialize} {
		if err := install(tx); err != nil {
			return err
		}
	}
	return platform.InitializeIdentity(tx, "worker")
}

func fixtureExec(t *testing.T, db *platform.Database, query string, args ...any) {
	t.Helper()
	if _, err := db.SQL.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func upgradeFixture(t *testing.T, role string, version int) *platform.Database {
	t.Helper()
	initialize := map[string]func(*sql.Tx) error{"control": cluster.Initialize, "worker": workerAfterOwnershipMerge, "registry": registry.Initialize}[role]
	historicalWorker := role == "worker" && version >= oldest && version < 54
	if historicalWorker {
		initialize = workerBeforeOwnershipMerge
	}
	db, err := platform.OpenDatabase(t.TempDir(), initialize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	switch role {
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

		fixtureExec(t, db, `INSERT INTO cluster_nodes VALUES
 ('worker','training','http://worker','v1:legacy-worker-token-with-a-prefix',1,'worker','10.0.0.1'),
 ('registry','registry','https://registry','legacy-registry-token-for-migration',2,'registry','');
 INSERT INTO member_node_resources SELECT id,'worker','ready','container','training',2222,'',123,'create','' FROM members;
 INSERT INTO member_key_sync SELECT id,'worker','pending','' FROM members;
 UPDATE member_node_permissions SET permissions='{"all_nodes":false,"node_ids":["worker"]}'`)
		if version == oldest {
			fixtureExec(t, db, `DROP TRIGGER link_guard_node_ip; DROP TRIGGER link_guard_node_delete;
 DROP TABLE link_endpoints; DROP TABLE link_nodes; DROP TABLE link_connections; DROP TABLE link_settings`)
		} else {
			fixtureExec(t, db, `INSERT INTO link_nodes(node,subnet,desired) VALUES('worker','10.240.0.0/24',1);
 INSERT INTO link_endpoints(node,container,ip,name,owner) VALUES('worker','container','10.240.0.2','training','alice')`)
		}
	case "worker":
		id := strings.Repeat("a", 64)
		if historicalWorker {
			fixtureExec(t, db, `INSERT INTO managed_containers VALUES(?,'unix:///test.sock','daemon','training','alice','{"port":2222}','fingerprint','create','',1,123)`, id)
		} else {
			// Since v54, managed_containers projects the owner from the owners table.
			fixtureExec(t, db, `INSERT INTO owners VALUES(?,'alice');
 INSERT INTO container_records VALUES(?,'unix:///test.sock','daemon','training','{"port":2222}','fingerprint','create','',1,123)`, id, id)
		}
		fixtureExec(t, db, `INSERT INTO member_container_slots(member_id,username,plan,deleted) VALUES('member','alice','{}',0);
 INSERT INTO rootless_container_owners VALUES(?,?,1,'admin')`, strings.Repeat("b", 64), id)
		if version == oldest {
			fixtureExec(t, db, `DROP TRIGGER link_guard_owner; DROP TRIGGER link_guard_release;
 DROP TABLE link_claims; DROP TABLE link_operations; DROP TABLE link_local`)
		} else {
			fixtureExec(t, db, "INSERT INTO link_claims SELECT id FROM managed_containers")
		}
		if historicalWorker && version <= 52 {
			seedStorage(t, db, version)
		}
	case "registry":
		fixtureExec(t, db, `INSERT INTO registry_control VALUES(1,'control');
 INSERT INTO registry_sessions VALUES('token','invitation','csrf','resource','{}','pending-registration',0,1234567890)`)
	}
	if version >= oldest && version <= 50 {
		fixtureExec(t, db, "DROP TABLE migration_archive")
	}
	fixtureExec(t, db, fmt.Sprintf("PRAGMA user_version=%d", version))
	return db
}

func seedStorage(t *testing.T, db *platform.Database, version int) {
	t.Helper()
	schema, err := os.ReadFile("testdata/storage-v52.sql")
	if err != nil {
		t.Fatal(err)
	}
	fixtureExec(t, db, string(schema))
	fixtureExec(t, db, `UPDATE settings SET value=json_set(value,'$.interval_minutes',30,'$.schedule_mode','interval'),schedule_last_run=100;
INSERT INTO jobs(id,status,trigger,created_by,created_at,finished_at,config) VALUES('saved-scan','completed','scheduled','scheduler',100,200,'{}');
INSERT INTO snapshot_records VALUES('saved-scan',1,'/','{"revision":1,"directory_analyses":{"/kept":{"files":5}}}');
INSERT INTO snapshot_nodes VALUES('saved-scan','/kept','/',0,'{"allocated":9}',NULL);
`)
	if version < 52 {
		fixtureExec(t, db, `DROP INDEX idx_directory_job;
CREATE TABLE snapshot_changes (job_id TEXT NOT NULL REFERENCES snapshot_records(job_id) ON DELETE CASCADE,path TEXT NOT NULL,revision INTEGER NOT NULL,PRIMARY KEY(job_id,path));
CREATE INDEX idx_snapshot_changes_revision ON snapshot_changes(job_id,revision);
INSERT INTO snapshot_changes VALUES('saved-scan','/kept',1);`)
	}
	if version <= 50 {
		fixtureExec(t, db, `ALTER TABLE settings ADD COLUMN analysis_user_id TEXT NOT NULL DEFAULT '';
 ALTER TABLE jobs ADD COLUMN analysis_user_id TEXT NOT NULL DEFAULT '';
 ALTER TABLE jobs ADD COLUMN analysis_status TEXT NOT NULL DEFAULT '';
 ALTER TABLE jobs ADD COLUMN analysis_error TEXT NOT NULL DEFAULT '';`)
	}
}
