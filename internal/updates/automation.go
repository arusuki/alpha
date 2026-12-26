package updates

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/updater"
)

// This journal covers preparation only. Attempted and the service receipt guard
// the separate, irreversible handoff to the installer.
type preparationRetry struct {
	Format       int       `json:"format"`
	Repo         string    `json:"repo"`
	Tag          string    `json:"tag"`
	ServicesOnly bool      `json:"services_only"`
	Attempts     int       `json:"attempts"`
	Next         time.Time `json:"next"`
}

const maxPreparationAttempts = 3

type retrySchedule struct {
	directory string
	journal   preparationRetry
	timer     *time.Timer
}

func (m *retrySchedule) load() error {
	raw, err := os.ReadFile(filepath.Join(m.directory, "update-retry.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var retry preparationRetry
	if json.Unmarshal(raw, &retry) != nil || retry.Format != 1 || !repoPattern.MatchString(retry.Repo) || updater.ValidateTag(retry.Tag) != nil || retry.Attempts < 1 || retry.Attempts > maxPreparationAttempts || retry.Next.IsZero() {
		return fmt.Errorf("invalid update retry journal; use a new data directory")
	}
	m.journal = retry
	return nil
}

func (m *retrySchedule) stop() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}

func (r *retrySchedule) persist(next preparationRetry) error {
	delay := time.Minute
	if next.Attempts > 1 {
		delay = 5 * time.Minute
	}
	next.Next = time.Now().Add(delay)
	if err := updater.WriteJSON(filepath.Join(r.directory, "update-retry.json"), next); err != nil {
		return err
	}
	r.journal = next
	return nil
}

// Reserve before spawning. A restart cannot reset the preparation budget.
func (r *retrySchedule) begin(plan updater.ServicePlan) (bool, time.Duration, error) {
	next := r.journal
	if next.Repo != plan.Repo || next.Tag != plan.Tag || next.ServicesOnly != plan.ServicesOnly {
		next = preparationRetry{Format: 1, Repo: plan.Repo, Tag: plan.Tag, ServicesOnly: plan.ServicesOnly}
	}
	if next.Attempts >= maxPreparationAttempts {
		return false, 0, nil
	}
	if delay := time.Until(next.Next); delay > 0 {
		return false, delay, nil
	}
	next.Attempts++
	if err := r.persist(next); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}

// A slow failed download starts a new backoff at completion.
func (r *retrySchedule) backoff(plan updater.ServicePlan) bool {
	retry := r.journal
	if retry.Tag != plan.Tag || retry.Repo != plan.Repo || retry.Attempts == 0 || retry.Attempts >= maxPreparationAttempts {
		return true
	}
	if err := r.persist(retry); err != nil {
		log.Printf("保存更新重试时间失败: %v", err)
		return false
	}
	return true
}

func (m *Manager) scheduleRetry(delay time.Duration) {
	m.retry.stop()
	m.retry.timer = time.AfterFunc(delay, func() {
		if err := m.Automatic(); err != nil {
			log.Printf("自动更新重试失败: %v", err)
		}
	})
}

// Saving configuration is successful even if the subsequent preflight fails.
func (m *Manager) reevaluate() {
	if err := m.Automatic(); err != nil {
		log.Printf("自动更新检查失败: %v", err)
	}
}

func (m *Manager) Automatic() error { return m.launch("", true) }

func (m *stateStore) automaticPlan() (*updater.ServicePlan, error) {
	r, c := m.state.Release, m.state.Config
	if !c.Automatic || r == nil || r.Repo != c.Repo || r.Prerelease && !c.Prerelease {
		return nil, nil
	}
	plan := m.updatePlan(r.Tag)
	if plan.ServicesOnly {
		attempted, err := updater.ServicesAttempted(m.directory, r.Tag)
		if err != nil {
			m.recordResult(plan, err)
			return nil, err
		}
		if attempted {
			return nil, nil
		}
	} else if m.state.Attempted == r.Tag || !updater.Newer(r.Tag, buildinfo.Version) {
		return nil, nil
	}
	// A recovery marker (or a stat error) must not consume an attempt.
	if err := checkRecovery(m.executable); err != nil {
		m.recordResult(plan, err)
		return nil, err
	}
	return &plan, nil
}

func (m *Manager) reserve(tag string, automatic bool) (*updater.ServicePlan, error) {
	if m.closed || m.plan != nil || m.preflight != nil {
		if automatic {
			return nil, nil
		}
		if m.closed {
			return nil, httpapi.NewError(503, "服务正在关闭")
		}
		return nil, httpapi.NewError(409, "更新已经排队")
	}
	if !automatic {
		plan := m.store.updatePlan(tag)
		return &plan, nil
	}
	m.retry.stop()
	plan, err := m.store.automaticPlan()
	if plan == nil {
		return nil, err
	}
	allowed, delay, err := m.retry.begin(*plan)
	if delay > 0 {
		m.scheduleRetry(delay)
	}
	if !allowed {
		return nil, err
	}
	return plan, nil
}
