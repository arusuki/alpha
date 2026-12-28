package updates

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/updater"
)

func TestFailureReportAndSuccessfulManualRetry(t *testing.T) {
	old := buildinfo.Version
	buildinfo.Version = "v0.8.0-rc1"
	t.Cleanup(func() { buildinfo.Version = old })
	for _, role := range []string{"control", "worker", "registry"} {
		t.Run(role, func(t *testing.T) {
			m := manager(t, role)
			m.store.executable = filepath.Join(m.store.directory, "bin", "project-alpha")
			configure(t, m, func(c *Config) {
				c.Automatic = true
				c.Command = filepath.Join(m.store.directory, "missing-updater")
				c.Prerelease = true
			})
			path := filepath.Join(m.store.directory, "update-result.json")
			// A new preflight failure must supersede a previous successful update.
			if err := updater.WriteJSON(path, m.store.resultPlan("").Result(nil)); err != nil {
				t.Fatal(err)
			}
			notice := release("new", "v0.8.0-rc2")
			notice.Prerelease = true
			if err := m.Receive(notice); err != nil {
				t.Fatal(err)
			}
			if err := m.Forwarded(notice); err != nil {
				t.Fatal(err)
			}
			if err := m.Automatic(); err == nil {
				t.Fatal("missing updater accepted")
			}
			health := m.Health()
			if health["update_state"] != "failed" || health["error"] == "" {
				t.Fatalf("failure hidden by old success: %v", health)
			}
			recovery := health["recovery"].(*updater.RecoveryInstructions)
			log, err := os.ReadFile(recovery.LogPath)
			if err != nil || !strings.Contains(string(log), health["error"].(string)) {
				t.Fatal("preflight failure absent from log", err)
			}
			for _, arg := range []string{m.store.directory, "--role", role, "--tag", notice.Tag, "--prerelease"} {
				if !strings.Contains(recovery.Command, arg) {
					t.Fatalf("retry missing %q: %s", arg, recovery.Command)
				}
			}
			if err := m.DeliveryFailed("downstream unavailable"); err != nil {
				t.Fatal(err)
			}
			// An offline CLI invocation publishes its own result without this manager.
			if err := updater.WriteJSON(path, m.store.resultPlan(notice.Tag).Result(nil)); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(m.store.settings.Path())
			if err != nil {
				t.Fatal(err)
			}
			previous := m.store.state.Error
			if previous == "" {
				t.Fatal("missing original failure")
			}
			for _, view := range []map[string]any{m.Health(), m.Settings().(map[string]any)["health"].(map[string]any)} {
				if view["update_state"] != "completed" || view["error"] != "" || view["recovery"].(*updater.RecoveryInstructions) != nil {
					t.Fatalf("manual success retained old failure: %v", view)
				}
				if view["delivery_error"] != "downstream unavailable" {
					t.Fatal("unrelated delivery failure disappeared")
				}
			}
			after, err := os.ReadFile(m.store.settings.Path())
			if err != nil || !bytes.Equal(before, after) || m.store.state.Error != previous {
				t.Fatal("read changed persisted or in-memory state", err)
			}
			restarted, err := New(m.store.directory, role, m.store.id)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			if restarted.Health()["update_state"] != "completed" || restarted.store.state.Error != "" {
				t.Fatal("failure returned after restart")
			}
			raw, err := os.ReadFile(restarted.store.settings.Path())
			var saved updater.UpdateState
			if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Error != "" || saved.DeliveryError != "downstream unavailable" {
				t.Fatal("restart did not clear just the stale marker", err)
			}
			if err := restarted.Trigger(notice.Tag); err == nil || restarted.Health()["update_state"] != "failed" {
				t.Fatal("manual trigger preflight failure was not persisted")
			}
		})
	}
}

func TestInvalidResultAndPendingRecovery(t *testing.T) {
	m := manager(t, "worker")
	m.store.executable = filepath.Join(m.store.directory, "project-alpha")
	path := filepath.Join(m.store.directory, "update-result.json")
	if err := os.WriteFile(path, []byte(`{"state":"completed","error":"stale"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if h := m.Health(); h["update_state"] != "failed" || !strings.Contains(h["error"].(string), "无效") {
		t.Fatal("invalid success accepted", h)
	}
	if err := m.Trigger("v0.8.0-rc2"); err == nil {
		t.Fatal("missing updater accepted")
	}
	marker := filepath.Join(m.store.directory, ".alpha-update-pending")
	if err := os.WriteFile(marker, []byte("recovery required"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !m.Health()["recovery"].(*updater.RecoveryInstructions).Required {
		t.Fatal("new recovery marker not reported")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if m.Health()["recovery"].(*updater.RecoveryInstructions).Required {
		t.Fatal("resolved recovery marker still reported")
	}
}

func TestStartupRequiresValidCompletionToClearFailure(t *testing.T) {
	for _, tc := range []struct{ name, result string }{
		{"missing", ""},
		{"invalid", `{"state":"completed","error":"invalid"}`},
		{"verifying", `{"state":"verifying","tag":"v0.3.3"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := manager(t, "worker")
			next := m.store.state
			next.Error = "previous failure"
			if err := m.store.commit(next); err != nil {
				t.Fatal(err)
			}
			if tc.result != "" {
				if err := os.WriteFile(filepath.Join(m.store.directory, "update-result.json"), []byte(tc.result), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(m.store.settings.Path())
			if err != nil {
				t.Fatal(err)
			}
			restarted, err := New(m.store.directory, "worker", m.store.id)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			after, err := os.ReadFile(m.store.settings.Path())
			if err != nil || !bytes.Equal(before, after) || restarted.store.state.Error != next.Error {
				t.Fatal("startup cleared an unresolved report", err)
			}
		})
	}
}

func TestResultReadDoesNotConsumeReportError(t *testing.T) {
	m := manager(t, "control")
	result := m.store.resultPlan("").Result(nil)
	m.store.reportError = "failed to persist result"
	m.store.reportFailedAt = result.Finished
	path := filepath.Join(m.store.directory, "update-result.json")
	if err := updater.WriteJSON(path, result); err != nil {
		t.Fatal(err)
	}
	if m.Health()["error"] != m.store.reportError {
		t.Fatal("old result hid newer persistence failure")
	}
	result.Finished = result.Finished.Add(time.Second)
	if err := updater.WriteJSON(path, result); err != nil {
		t.Fatal(err)
	}
	if m.Health()["error"] != "" || m.store.reportError == "" {
		t.Fatal("newer success not projected without mutating state")
	}
}
