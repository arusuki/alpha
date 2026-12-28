package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/platform"
)

func TestStartupRejectsBeforeMigration(t *testing.T) {
	for _, mode := range []string{"control", "worker", "registry"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			db, err := openServiceDatabase(dir, mode)
			if err != nil {
				t.Fatal(err)
			}
			defer db.SQL.Close()
			if _, err = db.SQL.Exec("PRAGMA user_version=54"); err != nil {
				t.Fatal(err)
			}
			if mode == "control" {
				if _, err = db.SQL.Exec("INSERT INTO cluster_nodes VALUES('worker','fixture','http://worker','unchanged',1,'worker','10.0.0.1')"); err != nil {
					t.Fatal(err)
				}
			}
			reject := func(as, reason string) {
				t.Helper()
				opened, err := openServiceDatabase(dir, as)
				if opened != nil {
					opened.SQL.Close()
				}
				if err == nil || !strings.Contains(err.Error(), reason) {
					t.Fatalf("startup as %s: %v", as, err)
				}
				version, role, err := db.DatabaseIdentity()
				if err != nil || version != 54 || role != mode {
					t.Fatal(version, role, err)
				}
				var count int
				if err = db.SQL.QueryRow("SELECT count(*) FROM audit WHERE action='database.upgrade'").Scan(&count); err != nil || count != 0 {
					t.Fatal(count, err)
				}
				if _, err = os.Lstat(filepath.Join(dir, "cluster-nodes.key")); !os.IsNotExist(err) {
					t.Fatal("rejected startup created node key", err)
				}
				if mode == "control" {
					var token string
					if err = db.SQL.QueryRow("SELECT token FROM cluster_nodes").Scan(&token); err != nil || token != "unchanged" {
						t.Fatal("rejected startup changed a node", err)
					}
				}
			}
			other := "control"
			if mode == other {
				other = "worker"
			}
			reject(other, "belongs to "+mode)
			name := filepath.Join(dir, "update-settings.json")
			for _, bad := range []string{
				`{"format":1,"revision":2}`,
				`{"format":2,"revision":2,"config":{"http_proxy":"old"}}`,
				`{"format":2,"revision":2,"config":{"command":"/alpha-updater","repo":"arusuki/alpha"},"release":{}}`,
				`{"format":2,"revision":2,"config":{"command":"/alpha-updater","repo":"arusuki/alpha"},"outbox":[{"repo":"arusuki/alpha"}]}`,
				`{"format":2,"revision":2,"config":{"command":"/alpha-updater","repo":"arusuki/alpha"},"outbox":[{"repo":"other/repo","tag":"v0.9.0","delivery":"notice","published_at":"2026-01-02T00:00:00Z"}]}`,
			} {
				if err = os.WriteFile(name, []byte(bad), 0o600); err != nil {
					t.Fatal(err)
				}
				reject(mode, "new data directory")
				if after, err := os.ReadFile(name); err != nil || !bytes.Equal(after, []byte(bad)) {
					t.Fatal("settings overwritten", err)
				}
			}
			good := fmt.Sprintf(`{"format":2,"revision":2,"config":{"command":%q,"repo":"arusuki/alpha"}}`, filepath.Join(dir, "alpha-updater"))
			if err = os.WriteFile(name, []byte(good), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, journal := range []string{"update-retry.json", "update-deliveries.json"} {
				path := filepath.Join(dir, journal)
				if err = os.WriteFile(path, []byte(`{"format":999}`), 0o600); err != nil {
					t.Fatal(err)
				}
				reject(mode, journal)
				if err = os.Rename(path, path+".bad"); err != nil {
					t.Fatal(err)
				}
			}
			reopened, err := openServiceDatabase(dir, mode)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.SQL.Close()
			if v, r, err := reopened.DatabaseState(); err != nil || v != platform.DatabaseVersion || r != mode {
				t.Fatal(v, r, err)
			}
		})
	}
}

func TestInvalidSettingsDoNotInitializeDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "update-settings.json"), []byte(`{"format":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if db, err := openServiceDatabase(dir, "control"); err == nil {
		db.SQL.Close()
		t.Fatal("accepted invalid configuration")
	}
	if _, err := os.Stat(filepath.Join(dir, "platform.sqlite3")); !os.IsNotExist(err) {
		t.Fatal("database initialized despite invalid configuration", err)
	}
}
