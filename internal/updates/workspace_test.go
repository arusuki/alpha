package updates

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/updater"
)

func TestServicesOnlyChecksWorkspaceWithoutRestart(t *testing.T) {
	testVersion(t)
	for _, connected := range []bool{true, false} {
		m := automaticManager(t, "worker")
		if connected {
			m.WorkspaceStatus(true, nil)
		} else {
			m.WorkspaceStatus(false, errors.New("image missing before preparation"))
		}
		if err := os.WriteFile(filepath.Join(m.store.directory, "prepare-noop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := updater.WriteJSON(filepath.Join(m.store.directory, "update-result.json"), map[string]string{"tag": buildinfo.Version, "state": "verifying"}); err != nil {
			t.Fatal(err)
		}
		if err := m.Trigger(buildinfo.Version); err != nil {
			t.Fatal(err)
		}
		finishPreparation(t, m)
		if !connected {
			if h := m.Health(); h["update_state"] != "verifying" {
				t.Fatal("used stale status after preparing the image", h)
			}
			m.WorkspaceStatus(true, nil)
		}
		if h := m.Health(); m.Handoff() != nil || h["update_state"] != "completed" || h["workspace_ready"] != true {
			t.Fatal(h)
		}
	}
}

func TestWorkspaceCheckAfterWorkerRestart(t *testing.T) {
	testVersion(t)
	for _, outcome := range []string{"connected", "failed", "wrong-version"} {
		t.Run(outcome, func(t *testing.T) {
			dir := t.TempDir()
			tag := buildinfo.Version
			if outcome == "wrong-version" {
				tag = "v0.8.5"
			}
			if err := updater.WriteJSON(filepath.Join(dir, "update-result.json"), map[string]string{"tag": tag, "state": "verifying"}); err != nil {
				t.Fatal(err)
			}
			m, err := New(dir, "worker", strings.Repeat("a", 32))
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			h := m.Health()
			if h["healthy"] != false || h["workspace_ready"] != false || h["update_state"] != "verifying" {
				t.Fatal("worker considered ready before helper", h)
			}
			if outcome == "failed" {
				m.WorkspaceStatus(false, errors.New("socket handshake failed"))
			} else {
				m.WorkspaceStatus(true, nil)
			}
			h = m.Health()
			if outcome == "connected" {
				if h["update_state"] != "completed" || h["healthy"] != true || h["workspace_ready"] != true {
					t.Fatal(h)
				}
				m.WorkspaceStatus(false, nil)
				if m.Health()["healthy"] != false {
					t.Fatal("lost socket was hidden")
				}
			} else {
				if h["update_state"] != "failed" || h["error"] == "" || h["recovery"].(*updater.RecoveryInstructions) == nil {
					t.Fatal(h)
				}
				if outcome == "failed" && !strings.Contains(h["error"].(string), "socket handshake failed") {
					t.Fatal(h)
				}
			}
			newManager, err := New(dir, "worker", strings.Repeat("a", 32))
			if err != nil {
				t.Fatal(err)
			}
			defer newManager.Close()
			if newManager.Health()["update_state"] != h["update_state"] {
				t.Fatal("lost result on restart", newManager.Health())
			}
		})
	}
}

func TestWorkspaceVerificationSurvivesRestartAfterInstall(t *testing.T) {
	testVersion(t)
	dir := t.TempDir()
	if err := updater.WriteJSON(filepath.Join(dir, "update-services.json"), map[string]string{"tag": buildinfo.Version, "state": "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := updater.WriteJSON(filepath.Join(dir, "update-result.json"), map[string]string{"tag": buildinfo.Version, "state": "verifying"}); err != nil {
		t.Fatal(err)
	}
	m, err := New(dir, "worker", strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	m.WorkspaceStatus(true, nil)
	if state := m.Health()["update_state"]; state != "completed" {
		t.Fatal(state)
	}
}
