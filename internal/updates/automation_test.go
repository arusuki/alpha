package updates

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/updater"
)

func automaticManager(t *testing.T, role string) *Manager {
	t.Helper()
	m := manager(t, role)
	m.store.executable = filepath.Join(m.store.directory, "project-alpha")
	command := filepath.Join(m.store.directory, "alpha-updater")
	if err := os.WriteFile(command, []byte(prepareHelperScript()), 0o700); err != nil {
		t.Fatal(err)
	}
	configure(t, m, func(c *Config) { c.Command = command })
	if err := os.WriteFile(filepath.Join(m.store.directory, "prepare-release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func testVersion(t *testing.T) {
	t.Helper()
	old := buildinfo.Version
	buildinfo.Version = "v0.3.2"
	t.Cleanup(func() { buildinfo.Version = old })
}

func finishPreparation(t *testing.T, m *Manager) {
	t.Helper()
	m.mu.Lock()
	run := m.preparation
	m.mu.Unlock()
	if run == nil {
		t.Fatal("preparation did not start")
	}
	select {
	case <-run.done:
	case <-time.After(5 * time.Second):
		t.Fatal("preparation did not finish")
	}
}

func retryNow(t *testing.T, m *Manager) {
	t.Helper()
	m.mu.Lock()
	m.retry.journal.Next = time.Now().Add(-time.Second)
	m.scheduleRetry(time.Millisecond)
	m.mu.Unlock()
}

func TestAutomaticReevaluatesSavedTargetForEveryRole(t *testing.T) {
	testVersion(t)
	for _, role := range []string{"control", "registry", "worker"} {
		t.Run(role, func(t *testing.T) {
			m := automaticManager(t, role)
			first := release("first", "v0.3.3")
			if err := m.Receive(first); err != nil {
				t.Fatal(err)
			}
			if err := m.Forwarded(first); err != nil {
				t.Fatal(err)
			}
			// Enabling automatic after acknowledgement must start the saved target.
			configure(t, m, func(c *Config) { c.Automatic = true })
			second := release("second", "v0.3.4")
			second.Published = second.Published.Add(time.Hour)
			if err := m.Receive(second); err != nil {
				t.Fatal(err)
			}
			if err := m.Automatic(); err != nil {
				t.Fatal(err)
			}
			finishPreparation(t, m)
			if m.plan.Tag != first.Tag {
				t.Fatal("in-flight plan changed")
			}
			m.Close()
			restarted, err := New(m.store.directory, role, m.store.id)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			restarted.store.executable = m.store.executable
			if err := restarted.Automatic(); err != nil {
				t.Fatal(err)
			}
			finishPreparation(t, restarted)
			if restarted.plan.Tag != second.Tag {
				t.Fatal("saved newer target was stranded")
			}
		})
	}
}

func TestPreparationRetriesPersistAndStopAtBudget(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "worker")
	configure(t, m, func(c *Config) { c.Automatic = true })
	if err := os.WriteFile(filepath.Join(m.store.directory, "prepare-fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	notice := release("first", "v0.3.3")
	if err := m.Receive(notice); err != nil {
		t.Fatal(err)
	}
	if err := m.Automatic(); err != nil {
		t.Fatal(err)
	}
	finishPreparation(t, m)
	if m.store.state.Attempted != "" || m.retry.journal.Attempts != 1 || m.retry.timer == nil {
		t.Fatal("preparation consumed installation guard or lost retry")
	}
	m.Close()
	restarted, err := New(m.store.directory, "worker", m.store.id)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	restarted.store.executable = m.store.executable
	if err := restarted.Automatic(); err != nil {
		t.Fatal(err)
	}
	if restarted.plan != nil || restarted.retry.journal.Attempts != 1 {
		t.Fatal("restart ignored persisted backoff")
	}
	for want := 2; want <= updater.MaxPreparationAttempts; want++ {
		restarted.mu.Lock()
		restarted.retry.journal.Next = time.Now().Add(-time.Second)
		restarted.mu.Unlock()
		if err := restarted.Automatic(); err != nil {
			t.Fatal(err)
		}
		finishPreparation(t, restarted)
		if restarted.retry.journal.Attempts != want {
			t.Fatal("retry budget not advanced")
		}
	}
	duplicate := notice
	duplicate.Delivery = "redelivery"
	duplicate.Published = duplicate.Published.Add(time.Hour)
	if err := restarted.Receive(duplicate); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Automatic(); err != nil {
		t.Fatal(err)
	}
	if restarted.plan != nil || restarted.retry.timer != nil || restarted.retry.journal.Attempts != updater.MaxPreparationAttempts {
		t.Fatal("exhausted tag retried")
	}
}

func TestPreflightFailureTimerRecoversWithoutNewNotice(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "control")
	configure(t, m, func(c *Config) {
		c.Automatic = true
		c.Command = filepath.Join(m.store.directory, "missing")
	})
	if err := m.Receive(release("first", "v0.3.3")); err != nil {
		t.Fatal(err)
	}
	if err := m.Automatic(); err == nil {
		t.Fatal("missing executable accepted")
	}
	if m.store.state.Attempted != "" {
		t.Fatal("preflight consumed installation guard")
	}
	configure(t, m, func(c *Config) { c.Command = filepath.Join(m.store.directory, "alpha-updater") })
	retryNow(t, m)
	select {
	case <-m.Requested:
	case <-time.After(5 * time.Second):
		t.Fatal("timer did not retry")
	}
	finishPreparation(t, m)
	if m.Handoff() == nil || m.retry.journal.Attempts != 2 || m.store.state.Attempted != "v0.3.3" {
		t.Fatal("retry did not prepare and guard handoff")
	}
}

func TestRecoveryMarkerBlocksAllAutomaticTargets(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "worker")
	configure(t, m, func(c *Config) { c.Automatic = true })
	if err := os.WriteFile(filepath.Join(m.store.directory, ".alpha-update-pending"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Receive(release("first", "v0.3.3")); err != nil {
		t.Fatal(err)
	}
	if err := m.Automatic(); err == nil {
		t.Fatal("recovery marker ignored")
	}
	if m.plan != nil || m.retry.timer != nil || m.retry.journal.Attempts != 0 {
		t.Fatal("uncertain installation scheduled retry")
	}
}

func TestServicePreparationFailureDoesNotConsumeReceipt(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "worker")
	configure(t, m, func(c *Config) { c.Automatic = true })
	if err := os.WriteFile(filepath.Join(m.store.directory, "prepare-fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Receive(release("current", buildinfo.Version)); err != nil {
		t.Fatal(err)
	}
	if err := m.Automatic(); err != nil {
		t.Fatal(err)
	}
	finishPreparation(t, m)
	if attempted, err := updater.ServicesAttempted(m.store.directory, buildinfo.Version); err != nil || attempted {
		t.Fatal("failed preparation consumed service receipt", err)
	}
	if err := os.Remove(filepath.Join(m.store.directory, "prepare-fail")); err != nil {
		t.Fatal(err)
	}
	retryNow(t, m)
	select {
	case <-m.Requested:
	case <-time.After(5 * time.Second):
		t.Fatal("service preparation did not retry")
	}
	finishPreparation(t, m)
	if attempted, err := updater.ServicesAttempted(m.store.directory, buildinfo.Version); err != nil || !attempted {
		t.Fatal("prepared services lack installation guard", err)
	}
}

func TestCurrentReleaseSkipsControlContainers(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "control")
	configure(t, m, func(c *Config) { c.Automatic = true })
	if err := m.Receive(release("current", buildinfo.Version)); err != nil {
		t.Fatal(err)
	}
	if err := m.Automatic(); err != nil {
		t.Fatal(err)
	}
	if m.plan != nil || m.retry.journal.Attempts != 0 {
		t.Fatal("same-version control update queued")
	}
}

// Block just the first protocol check. The subsequent preparation still uses
// the same test binary and handoff validation as a regular successful update.
func pauseProtocol(t *testing.T, m *Manager, fail bool) (started string, resume func()) {
	t.Helper()
	dir := m.store.directory
	started = filepath.Join(dir, "probe-started")
	release := filepath.Join(dir, "probe-release")
	script := `#!/bin/sh
dir=$(dirname "$0")
if [ "$1" = --service-protocol ] && [ ! -f "$dir/probe-started" ]; then
  : > "$dir/probe-started"
  while [ ! -f "$dir/probe-release" ]; do sleep 0.02; done
`
	if fail {
		script += "  exit 1\n"
	}
	script += "fi\n" + prepareHelperScript()
	if err := os.WriteFile(m.store.state.Config.Command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return started, func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPreflightLeavesReadsAvailableAndCloseCancelsIt(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "control")
	started, _ := pauseProtocol(t, m, false)
	result := make(chan error, 1)
	go func() { result <- m.Trigger("v0.3.3") }()
	waitFile(t, started)
	read := make(chan struct{})
	go func() {
		m.Settings()
		m.Health()
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(time.Second):
		t.Fatal("preflight blocked readers")
	}
	if m.Trigger("") == nil || m.Save(m.store.state.Revision, m.store.state.Config) == nil || m.SaveGitHubToken(m.store.state.Revision, "", true) == nil {
		t.Fatal("preflight allowed another launch or a configuration change")
	}
	if err := m.Automatic(); err != nil || m.retry.journal.Attempts != 0 || m.store.state.Error != "" {
		t.Fatal("busy request changed state", err)
	}
	closed := make(chan struct{})
	go func() {
		m.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not interrupt the protocol command")
	}
	if err := <-result; err == nil || m.preflight != nil || m.preparation != nil || m.retry.timer != nil {
		t.Fatal("canceled preflight was not joined", err)
	}
}

func TestSupersededPreflightUsesNewReleaseAndLatestToken(t *testing.T) {
	testVersion(t)
	m := automaticManager(t, "worker")
	t.Setenv("ALPHA_TEST_EXPECT_GITHUB_TOKEN", "new-token-fixture")
	configure(t, m, func(c *Config) { c.Automatic = true })
	first := release("first", "v0.3.3")
	if err := m.Receive(first); err != nil {
		t.Fatal(err)
	}
	started, resume := pauseProtocol(t, m, true)
	result := make(chan error, 1)
	go func() { result <- m.Automatic() }()
	waitFile(t, started)
	second := release("second", "v0.3.4")
	second.Published = first.Published.Add(time.Hour)
	if err := m.Receive(second); err != nil {
		t.Fatal(err)
	}
	if err := m.ApplyGitHubToken("new-token-fixture"); err != nil {
		t.Fatal(err)
	}
	resume()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	finishPreparation(t, m)
	if m.Handoff() == nil || m.plan.Tag != second.Tag || m.retry.journal.Tag != second.Tag || m.retry.journal.Attempts != 1 {
		t.Fatal("superseded preflight affected the new release")
	}
	if _, err := os.Stat(filepath.Join(m.store.directory, "update-result.json")); !os.IsNotExist(err) {
		t.Fatal("superseded failure published a result", err)
	}
}
