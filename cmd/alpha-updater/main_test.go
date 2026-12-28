package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"project-alpha/internal/cluster"
	"project-alpha/internal/nodecatalog"
	"project-alpha/internal/platform"
)

const (
	oldest  = 50
	nodeKey = "cluster-nodes.key"
)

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
	for _, entry := range []string{"--database-only", "_migrate"} {
		t.Run(entry+"/control/v54/empty", func(t *testing.T) {
			db, err := platform.OpenDatabase(t.TempDir(), cluster.Initialize)
			if err != nil {
				t.Fatal(err)
			}
			defer db.SQL.Close()
			fixtureExec(t, db, "PRAGMA user_version=54")
			command := upgradeCommand{binary, entry, "control"}
			command.upgrade(t, db, 54, nil)
		})
		for _, role := range []string{"control", "worker", "registry"} {
			command := upgradeCommand{binary, entry, role}
			for _, file := range []string{"update-settings.json", "update-retry.json", "update-deliveries.json"} {
				t.Run(entry+"/"+role+"/reject-"+file, func(t *testing.T) {
					db := upgradeFixture(t, role, 54)
					path := filepath.Join(db.Directory, file)
					before := []byte(`{"format":999}`)
					if file == "update-settings.json" {
						before = []byte(`{"format":1,"revision":2,"config":{"command":"/alpha-updater","repo":"arusuki/alpha"}}`)
					}
					if err := os.WriteFile(path, before, 0o600); err != nil {
						t.Fatal(err)
					}
					command.reject(t, db, "new data directory")
					readNodeKey(t, db, false)
					if len(backups(t, db)) != 0 {
						t.Fatal("failed preflight created a backup")
					}
					if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
						t.Fatal("rejected settings modified", err)
					}
				})
			}
			for version := oldest; version < platform.DatabaseVersion; version++ {
				name := fmt.Sprintf("%s/%s/v%d", entry, role, version)
				t.Run(name, func(t *testing.T) {
					db := upgradeFixture(t, role, version)
					command.upgrade(t, db, version, nil)
				})
				t.Run(name+"/rollback", func(t *testing.T) {
					db := upgradeFixture(t, role, version)
					fixtureExec(t, db, `CREATE TRIGGER reject_upgrade BEFORE INSERT ON audit WHEN NEW.action='database.upgrade'
 BEGIN SELECT RAISE(ABORT,'injected audit failure'); END`)
					command.reject(t, db, "injected audit failure")
					retained := readNodeKey(t, db, role == "control")
					fixtureExec(t, db, "DROP TRIGGER reject_upgrade")
					if role == "control" && version == 54 {
						command.checkInvalidKey(t, db, retained)
					}
					command.upgrade(t, db, version, retained)
				})
			}
			// Rejected markers need ordinary data, not retired schema fixtures.
			for _, version := range []int{0, 1, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49, platform.DatabaseVersion + 1} {
				t.Run(fmt.Sprintf("%s/%s/v%d/reject", entry, role, version), func(t *testing.T) {
					db := upgradeFixture(t, role, version)
					command.reject(t, db, "unsupported database version")
					readNodeKey(t, db, false)
					if len(backups(t, db)) != 0 {
						t.Fatal("unsupported schema triggered backup")
					}
				})
			}
		}
	}
}

type upgradeCommand struct{ binary, entry, role string }

func (u upgradeCommand) run(t *testing.T, db *platform.Database, failure string) {
	t.Helper()
	var cmd *exec.Cmd
	if u.entry == "_migrate" {
		lock, err := db.LockService()
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		cmd = exec.Command(u.binary, u.entry, u.role, db.Directory)
		cmd.ExtraFiles = []*os.File{lock}
	} else {
		cmd = exec.Command(u.binary, u.entry, "--data-dir", db.Directory)
	}
	output, err := cmd.CombinedOutput()
	if failure != "" {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() <= 0 || !strings.Contains(string(output), failure) || !strings.Contains(string(output), "existing data preserved") {
			t.Fatalf("expected nonzero exit with %q: %v\n%s", failure, err, output)
		}
	} else if err != nil {
		t.Fatalf("upgrade command: %v\n%s", err, output)
	}
}

func (u upgradeCommand) reject(t *testing.T, db *platform.Database, reason string) {
	t.Helper()
	before := snapshot(t, db.SQL)
	u.run(t, db, reason)
	if !reflect.DeepEqual(before, snapshot(t, db.SQL)) {
		t.Fatal("rejected migration changed version, schema or data")
	}
}

// The key is outside the transaction. A retry must reuse the exact file left by rollback.
func (u upgradeCommand) checkInvalidKey(t *testing.T, db *platform.Database, retained []byte) {
	t.Helper()
	path := filepath.Join(db.Directory, nodeKey)
	for _, fault := range []struct {
		data   []byte
		mode   os.FileMode
		reason string
	}{
		{retained, 0o644, "permissions 0600"},
		{retained[:8], 0o600, "invalid credential encryption key"},
	} {
		if err := os.WriteFile(path, fault.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, fault.mode); err != nil {
			t.Fatal(err)
		}
		u.reject(t, db, fault.reason)
		info, err := os.Lstat(path)
		if err != nil || info.Mode() != fault.mode {
			t.Fatal("changed invalid key permissions", err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, fault.data) {
			t.Fatal("replaced invalid key", err)
		}
	}
	if err := os.WriteFile(path, retained, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readNodeKey(t *testing.T, db *platform.Database, expected bool) []byte {
	t.Helper()
	path := filepath.Join(db.Directory, nodeKey)
	info, err := os.Lstat(path)
	if !expected {
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unexpected node key", err)
		}
		return nil
	}
	if err != nil || info.Mode() != 0o600 || info.Size() != 32 {
		t.Fatal("invalid node key", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func backups(t *testing.T, db *platform.Database) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(db.Directory, "platform.sqlite3.backup-*"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

type dbSnapshot map[string][]map[string]any

func readRows(t *testing.T, db *sql.DB, query string) []map[string]any {
	t.Helper()
	rows, err := platform.Rows(db.Query(query))
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func snapshot(t *testing.T, db *sql.DB) dbSnapshot {
	t.Helper()
	data := dbSnapshot{
		"version": readRows(t, db, "PRAGMA user_version"),
		"schema":  readRows(t, db, "SELECT type,name,sql FROM sqlite_master ORDER BY type,name"),
	}
	for _, row := range data["schema"] {
		name := row["name"].(string)
		if row["type"] == "table" || name == "managed_containers" {
			data[name] = readRows(t, db, `SELECT * FROM "`+name+`" ORDER BY 1`)
		}
	}
	return data
}

func (u upgradeCommand) upgrade(t *testing.T, db *platform.Database, version int, retained []byte) {
	t.Helper()
	before := snapshot(t, db.SQL)
	expected := len(backups(t, db))
	u.run(t, db, "")
	if v, r, err := db.DatabaseState(); err != nil || v != platform.DatabaseVersion || r != u.role {
		t.Fatal("wrong schema or role", v, r, err)
	}
	after := snapshot(t, db.SQL)
	hasNodes := len(before["cluster_nodes"]) != 0
	key := readNodeKey(t, db, hasNodes)
	if retained != nil && !bytes.Equal(key, retained) {
		t.Fatal("retry replaced the retained key")
	}
	if len(readRows(t, db.SQL, "PRAGMA foreign_key_check")) != 0 || len(readRows(t, db.SQL, "SELECT * FROM audit WHERE action='database.upgrade'")) != 1 {
		t.Fatal("invalid foreign keys or upgrade audit")
	}
	if version == 54 && !reflect.DeepEqual(before["schema"], after["schema"]) {
		t.Fatal("token migration changed the schema")
	}
	if u.entry == "--database-only" {
		expected++
		paths := backups(t, db)
		if len(paths) != expected {
			t.Fatal("missing pre-upgrade backup")
		}
		path := paths[len(paths)-1]
		if info, err := os.Lstat(path); err != nil || info.Mode() != 0o600 {
			t.Fatal("invalid database backup permissions", err)
		}
		backup, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer backup.Close()
		if !reflect.DeepEqual(before, snapshot(t, backup)) {
			t.Fatal("backup did not preserve original schema and data")
		}
	}
	switch u.role {
	case "control":
		checkNodeTokens(t, db, before["cluster_nodes"], after["cluster_nodes"])
	case "worker":
		checkWorker(t, db, version, before)
	}
	for table, rows := range before {
		switch table {
		case "schema", "version", "audit", "sqlite_sequence":
			continue
		}
		if !reflect.DeepEqual(rows, after[table]) {
			t.Fatalf("migration changed %s", table)
		}
	}
	u.run(t, db, "")
	if !reflect.DeepEqual(after, snapshot(t, db.SQL)) || !bytes.Equal(key, readNodeKey(t, db, hasNodes)) || len(backups(t, db)) != expected {
		t.Fatal("repeat migration changed the database, key or backups")
	}
}

func checkNodeTokens(t *testing.T, db *platform.Database, before, after []map[string]any) {
	t.Helper()
	instanceID, err := db.CheckMode("control")
	if err != nil {
		t.Fatal(err)
	}
	catalog := nodecatalog.Catalog{DB: db.SQL, Directory: db.Directory, InstanceID: instanceID}
	if len(after) != len(before) {
		t.Fatal("lost control nodes")
	}
	for i, row := range before {
		id, token := row["id"].(string), row["token"].(string)
		stored := after[i]["token"].(string)
		node, err := catalog.Get(id)
		if err != nil || node.Token != token || !strings.HasPrefix(stored, "v1:") || strings.Contains(stored, token) {
			t.Fatal("node token did not round-trip", id, err)
		}
		row["token"] = stored
	}
}

func checkWorker(t *testing.T, db *platform.Database, version int, before dbSnapshot) {
	t.Helper()
	read := func(query string) []map[string]any { return readRows(t, db.SQL, query) }
	if len(read("SELECT id FROM container_records WHERE name='training'")) != 1 ||
		len(read("SELECT 1 FROM sqlite_master WHERE type='view' AND name='managed_containers'")) != 1 {
		t.Fatal("invalid ownership projection")
	}
	if version > 52 {
		return
	}
	for _, table := range []string{"jobs", "snapshot_records", "snapshot_nodes"} {
		name := "archived_" + table
		if table == "jobs" {
			name = "archived_scan_jobs"
		}
		before[name] = before[table]
		delete(before, table)
	}
	if version < 52 {
		before["archived_snapshot_records"][0]["metadata"] = `{"revision":1}`
		delete(before, "snapshot_changes")
	}
	for _, job := range before["archived_scan_jobs"] {
		delete(job, "analysis_user_id")
		delete(job, "analysis_status")
		delete(job, "analysis_error")
	}
	delete(before, "settings")
	delete(before, "migration_archive")
	if len(read("SELECT name FROM sqlite_master WHERE name IN ('snapshot_changes','idx_snapshot_changes_revision')")) != 0 ||
		len(read("SELECT name FROM sqlite_master WHERE name IN ('jobs','snapshot_nodes','snapshot_records','settings')")) != 0 ||
		version < 52 && (len(read("SELECT data FROM migration_archive WHERE source='snapshot_changes' AND json_extract(data,'$.path')='/kept' AND json_extract(data,'$.revision')=1")) != 1 ||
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
