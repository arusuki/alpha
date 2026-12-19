package platform

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
)

// Regenerate before builds after fetching tags. Only actual ancestor tags can
// occupy the three released update slots; working-tree changes remain pending.
//
//go:generate python3 ../../scripts/upgrade-history.py --write
//go:embed upgrade_history.json
var upgradeHistoryJSON []byte

const retainedDatabaseUpdates = 3

type taggedDatabaseUpdate struct {
	Tag  string `json:"tag"`
	From int    `json:"from"`
	To   int    `json:"to"`
}
type databaseUpgradeHistory struct {
	BaseSchema int                    `json:"base_schema"`
	Updates    []taggedDatabaseUpdate `json:"updates"`
}
type databaseUpgrade struct {
	From, To int
}

// Consecutive versions form one chain, shared by startup and the updater.
var databaseUpgrades = []databaseUpgrade{{47, 48}, {48, 49}, {49, 50}, {50, 51}, {51, 52}, {52, 53}}

func (step databaseUpgrade) apply(tx *sql.Tx) error {
	switch step.From {
	case 47:
		// Provider settings were subsequently archived as stored.
		return nil
	case 48:
		return upgradeMemberNodePermissions(tx)
	case 49:
		return upgradeInterconnect(tx)
	case 50:
		return archiveRetiredFeatures(tx)
	case 51, 52:
		var role string
		if err := tx.QueryRow("SELECT mode FROM service_identity WHERE id=1").Scan(&role); err != nil {
			return err
		}
		if role != "worker" {
			return nil
		}
		if step.From == 52 {
			// Retain historical rows in place, including opaque metadata and foreign keys.
			_, err := tx.Exec(`ALTER TABLE settings RENAME TO archived_scan_settings;
 ALTER TABLE jobs RENAME TO archived_scan_jobs;
 ALTER TABLE snapshot_records RENAME TO archived_snapshot_records;
 ALTER TABLE snapshot_nodes RENAME TO archived_snapshot_nodes;`)
			return err
		}
		_, err := tx.Exec(archiveStorage)
		return err
	default:
		return fmt.Errorf("unknown database upgrade from schema %d", step.From)
	}
}

func databaseUpgradePlan(version int) ([]databaseUpgrade, error) {
	var history databaseUpgradeHistory
	if err := json.Unmarshal(upgradeHistoryJSON, &history); err != nil {
		return nil, fmt.Errorf("invalid embedded database upgrade history: %w", err)
	}
	return planDatabaseUpgrade(history, databaseUpgrades, DatabaseVersion, version)
}

func planDatabaseUpgrade(history databaseUpgradeHistory, steps []databaseUpgrade, current, version int) ([]databaseUpgrade, error) {
	if history.BaseSchema <= 0 || len(history.Updates) > retainedDatabaseUpdates {
		return nil, fmt.Errorf("invalid database upgrade history; retain at most %d tagged updates", retainedDatabaseUpdates)
	}
	last := history.BaseSchema
	tags := map[string]bool{}
	boundaries := map[int]bool{last: true}
	for _, update := range history.Updates {
		if update.Tag == "" || tags[update.Tag] || update.From != last || update.To <= update.From {
			return nil, fmt.Errorf("invalid tagged database update: %+v", update)
		}
		tags[update.Tag] = true
		boundaries[update.To] = true
		last = update.To
	}
	if last > current {
		return nil, fmt.Errorf("tagged database history is newer than schema %d", current)
	}
	if version < history.BaseSchema || version > current {
		return nil, fmt.Errorf("unsupported database version %d; retained upgrade window is schema %d through %d (latest %d tagged updates with changes); existing data preserved; upgrade through an intermediate tagged release", version, history.BaseSchema, current, retainedDatabaseUpdates)
	}
	cursor := history.BaseSchema
	known := map[int]bool{cursor: true}
	var plan []databaseUpgrade
	for _, step := range steps {
		if step.To <= history.BaseSchema {
			continue
		}
		if step.From != cursor || step.To != step.From+1 || step.To > current {
			return nil, fmt.Errorf("missing or invalid database upgrade step at schema %d; regenerate upgrade history and maintain the retained migration chain", cursor)
		}
		if step.From >= version {
			plan = append(plan, step)
		}
		cursor = step.To
		known[cursor] = true
	}
	if cursor != current || !known[version] {
		return nil, fmt.Errorf("no complete database upgrade path from %d to %d", version, current)
	}
	for boundary := range boundaries {
		if !known[boundary] {
			return nil, fmt.Errorf("missing tagged database boundary %d", boundary)
		}
	}
	return plan, nil
}
