package updater

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Read all files required by updates.New before a release changes the database.
type ServiceFiles struct {
	Settings   *UpdateState
	Retry      PreparationRetry
	Deliveries DeliveryJournal
}

func (s *SettingsStore) Read() (*ServiceFiles, error) {
	saved, err := s.readSettings()
	if err != nil {
		return nil, fmt.Errorf("update-settings.json: %w", err)
	}
	files := &ServiceFiles{Settings: saved}
	if err := files.Retry.read(s.Directory); err != nil {
		return nil, fmt.Errorf("update-retry.json: %w", err)
	}
	if err := files.Deliveries.read(s.Directory); err != nil {
		return nil, fmt.Errorf("update-deliveries.json: %w", err)
	}
	return files, nil
}

// This journal covers preparation only. Attempted and the service receipt guard
// the separate, irreversible handoff to the installer.
type PreparationRetry struct {
	Format       int       `json:"format"`
	Repo         string    `json:"repo"`
	Tag          string    `json:"tag"`
	ServicesOnly bool      `json:"services_only"`
	Attempts     int       `json:"attempts"`
	Next         time.Time `json:"next"`
}

const MaxPreparationAttempts = 3

type NodeDelivery struct {
	Release   ReleaseNotice `json:"release"`
	Delivered bool          `json:"delivered"`
}
type DeliveryJournal struct {
	Format int                                `json:"format"`
	Nodes  map[string]map[string]NodeDelivery `json:"nodes"`
}

func (j *PreparationRetry) read(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "update-retry.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var retry PreparationRetry
	if json.Unmarshal(raw, &retry) != nil || retry.Format != 1 || !repoPattern.MatchString(retry.Repo) || ValidateTag(retry.Tag) != nil || retry.Attempts < 1 || retry.Attempts > MaxPreparationAttempts || retry.Next.IsZero() {
		return fmt.Errorf("invalid update retry journal; use a new data directory")
	}
	*j = retry
	return nil
}

func (j *DeliveryJournal) read(dir string) error {
	*j = DeliveryJournal{Format: 1, Nodes: map[string]map[string]NodeDelivery{}}
	raw, err := os.ReadFile(filepath.Join(dir, "update-deliveries.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved DeliveryJournal
	if json.Unmarshal(raw, &saved) != nil || saved.Format != 1 || saved.Nodes == nil {
		return fmt.Errorf("invalid update delivery journal; use a new data directory")
	}
	for id, channels := range saved.Nodes {
		if id == "" || len(channels) == 0 {
			return fmt.Errorf("invalid update delivery target; use a new data directory")
		}
		for channel, delivery := range channels {
			if delivery.Release.Validate() != nil || channel != delivery.Release.Channel() {
				return fmt.Errorf("invalid queued update release; use a new data directory")
			}
		}
	}
	*j = saved
	return nil
}

func (r ReleaseNotice) Channel() string {
	if r.Prerelease {
		return "prerelease"
	}
	return "stable"
}
