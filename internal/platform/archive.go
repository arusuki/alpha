package platform

import (
	"database/sql"
	_ "embed"
	"fmt"
)

const archiveSchema = `
CREATE TABLE migration_archive (
 source TEXT NOT NULL, data TEXT NOT NULL CHECK(json_valid(data))
);`

// Schema 48 only changed provider settings. Archive those values as stored.
func retiredSchemaStep(*sql.Tx) error { return nil }

//go:embed archive_worker.sql
var archiveWorker string

//go:embed archive_reports.sql
var archiveReports string

//go:embed archive_model.sql
var archiveModel string

//go:embed archive_control.sql
var archiveControl string

//go:embed archive_members.sql
var archiveMembers string

//go:embed archive_control_cli.sql
var archiveControlCLI string

//go:embed archive_worker_cli.sql
var archiveWorkerCLI string

func archiveRetiredFeatures(tx *sql.Tx) error {
	if _, err := tx.Exec(archiveSchema); err != nil {
		return err
	}
	// Older workers can contain reports and provider settings, independently of the control.
	if err := archiveIfPresent(tx, "agent_settings", archiveModel); err != nil {
		return err
	}
	if err := archiveIfPresent(tx, "agent_sessions", archiveReports); err != nil {
		return err
	}
	if err := archiveIfPresent(tx, "assistant_sessions", archiveControl); err != nil {
		return err
	}
	if err := archiveIfPresent(tx, "member_assistant_sessions", archiveMembers); err != nil {
		return err
	}
	if err := archiveIfPresent(tx, "chat_cli_settings", archiveControlCLI); err != nil {
		return err
	}
	if err := archiveIfPresent(tx, "member_cli_configs", archiveWorkerCLI); err != nil {
		return err
	}
	return archiveIfPresent(tx, "settings", archiveWorker)
}

func archiveIfPresent(tx *sql.Tx, table, script string) error {
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", table).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if table == "agent_sessions" {
		var scheduled bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('agent_sessions') WHERE name='scheduled_job_id')").Scan(&scheduled); err != nil {
			return err
		}
		if !scheduled {
			if _, err := tx.Exec("ALTER TABLE agent_sessions ADD COLUMN scheduled_job_id TEXT"); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(script); err != nil {
		return fmt.Errorf("archive %s: %w", table, err)
	}
	return nil
}
