// Package updates defines management protocol v1. Its health, settings and
// release messages remain stable independently of the business API protocols.
package updates

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/updater"
)

const (
	Path        = "/api/management/v1"
	WebhookPath = "/api/webhooks/github"
	Protocol    = 1
)

type Manager struct {
	mu             sync.Mutex
	store          stateStore
	deliveries     deliveryStore
	retry          retrySchedule
	Requested      chan struct{}
	preflight      *commandRun
	preparation    *commandRun
	plan           *updater.ServicePlan
	ready, closed  bool
	workspaceReady bool
	workspaceError string
}

func New(directory, role, id string) (*Manager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	settings := updater.SettingsStore{Directory: directory, Role: role, InstanceID: id}
	files, err := settings.Read()
	if err != nil {
		return nil, err
	}
	if files.Settings == nil {
		files.Settings = &updater.UpdateState{Revision: 1, Config: Config{Command: filepath.Join(filepath.Dir(exe), "alpha-updater"), Repo: "arusuki/alpha"}}
		if err = files.Settings.Config.Validate(role); err != nil {
			return nil, err
		}
	}
	m := &Manager{
		store:      stateStore{directory: directory, role: role, id: id, executable: exe, settings: settings, state: *files.Settings},
		deliveries: deliveryStore{directory: directory, journal: files.Deliveries},
		retry:      retrySchedule{directory: directory, journal: files.Retry},
		Requested:  make(chan struct{}, 1),
	}
	if err = m.store.clearCompletedError(); err != nil {
		return nil, fmt.Errorf("清理更新失败标记: %w", err)
	}
	return m, nil
}

func (m *Manager) Settings() any {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.store.state.Config
	c.Proxy = publicProxy(c)
	c.HasSecret = c.WebhookSecret != ""
	c.WebhookSecret = ""
	c.HasGitHubToken = c.GitHubToken != ""
	c.GitHubToken = ""
	return map[string]any{"revision": m.store.state.Revision, "config": c, "health": m.health(), "webhook_path": WebhookPath}
}

func (m *Manager) saveLocked(revision int, c Config) error {
	if m.plan != nil || m.preflight != nil {
		return httpapi.NewError(409, "正在更新，请稍后修改设置")
	}
	return m.store.save(revision, c)
}

func (m *Manager) Save(revision int, c Config) error {
	m.mu.Lock()
	err := m.saveLocked(revision, c)
	m.mu.Unlock()
	if err == nil {
		m.reevaluate()
	}
	return err
}

// GitHubToken returns the control's shared credential or a node's received copy.
// Only control may source the shared token from its service environment.
func (m *Manager) GitHubToken() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.githubToken()
}

func (m *Manager) GitHubTokenSettings() any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]any{"revision": m.store.state.Revision, "has_token": m.store.state.Config.GitHubToken != "", "has_environment_token": m.store.state.Config.GitHubToken == "" && m.store.githubToken() != ""}
}

func (m *Manager) SaveGitHubToken(revision int, token string, clear bool) error {
	if m.store.role != "control" {
		return httpapi.NewError(403, "GitHub Token 只能在总控配置")
	}
	m.mu.Lock()
	c := m.store.state.Config
	c.GitHubToken, c.ClearGitHubToken = token, clear
	err := m.saveLocked(revision, c)
	m.mu.Unlock()
	if err == nil {
		m.reevaluate()
	}
	return err
}

func (m *Manager) ApplyGitHubToken(token string) error {
	m.mu.Lock()
	changed := m.store.state.Config.GitHubToken != token
	err := m.store.applyGitHubToken(token)
	m.mu.Unlock()
	if err == nil && changed {
		m.reevaluate()
	}
	return err
}

// The installation result is the only durable workspace check. A failed
// write leaves the same tag available on the next connection or restart.
func (m *Manager) WorkspaceStatus(ready bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.store.role != "worker" {
		return
	}
	m.workspaceReady = ready
	m.workspaceError = ""
	if err != nil {
		m.workspaceError = err.Error()
	}
	if m.plan == nil && (ready || err != nil) {
		m.store.finishWorkspaceCheck(ready, m.workspaceError)
	}
}

func (m *Manager) health() map[string]any {
	pending := len(m.store.state.Outbox)
	if m.store.role == "control" {
		pending += m.deliveries.pendingCount(m.store.state.Config.Repo)
	}
	health := m.store.health(m.plan != nil, m.ready, pending)
	if m.store.role == "worker" {
		health["healthy"] = m.workspaceReady
		health["workspace_ready"] = m.workspaceReady
		health["workspace_error"] = m.workspaceError
	}
	return health
}

func (m *Manager) Health() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.health()
}

func (m *Manager) Pending() *Release {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.pending()
}

func (m *Manager) Forwarded(r Release) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.forwarded(r)
}

// Receive durably retains the latest publication, making duplicate and reordered
// deliveries harmless even across service restarts.
func (m *Manager) Receive(r Release) error {
	if err := r.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.receive(r)
}

func (m *Manager) DeliveryFailed(message string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.deliveryFailed(message)
}

func (m *Manager) QueueDeliveries(r Release, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deliveries.queue(m.store.state.Config.Repo, r, ids)
}

func (m *Manager) PendingForNode(id string) []Release {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deliveries.pending(m.store.state.Config.Repo, id)
}

func (m *Manager) DeliveredToNode(id string, r Release) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deliveries.delivered(id, r)
}

func (m *Manager) Handoff() *updater.Handoff {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.plan == nil || !m.ready {
		return nil
	}
	return &updater.Handoff{Command: m.plan.Command, PlanPath: filepath.Join(m.store.directory, "update-service.json")}
}

// Close joins both stages before the service releases its data directory.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.retry.stop()
	runs := [...]*commandRun{m.preflight, m.preparation}
	for _, run := range runs {
		if run != nil {
			run.cancel()
		}
	}
	m.mu.Unlock()
	for _, run := range runs {
		if run != nil {
			<-run.done
		}
	}
}
