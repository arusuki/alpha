package updater

import (
	"testing"

	"project-alpha/internal/platform"
)

func checkLinkSchema(t *testing.T, db *platform.Database, role string) {
	t.Helper()
	var tables, triggers int
	err := db.SQL.QueryRow("SELECT count(*) FILTER(WHERE type='table'),count(*) FILTER(WHERE type='trigger') FROM sqlite_master WHERE name LIKE 'link_%'").Scan(&tables, &triggers)
	want := map[string]int{"control": 4, "worker": 3, "registry": 0}[role]
	if err != nil || tables != want || want > 0 && triggers != 2 || want == 0 && triggers != 0 {
		t.Fatalf("interconnect schema for %s: %d tables %d triggers (%v)", role, tables, triggers, err)
	}
}
