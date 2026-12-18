package storage

import (
	"encoding/json"

	"project-alpha/internal/httpapi"
)

// Service is the shared entry point for record reads and incremental exploration.
type Service struct {
	DB      *Store
	Manager *Manager
}

func NewService(db *Store, manager *Manager) *Service    { return &Service{db, manager} }
func (s *Service) Job(id string) (map[string]any, error) { return s.DB.job(id) }

// ReadSnapshot applies the same owner overrides used by the web view.
func (s *Service) ReadSnapshot(id string) (*Snapshot, error) {
	snapshot, err := s.DB.readSnapshot(id)
	if err != nil {
		return nil, err
	}
	owners, err := s.DB.owners()
	if err != nil {
		return nil, err
	}
	ApplyContainerOwners(snapshot.Containers, owners)
	return snapshot, nil
}

func (s *Service) Snapshot(id string) (object, error) {
	snapshot, err := s.DB.readSnapshot(id)
	if err != nil {
		return nil, err
	}
	var result object
	snapshot.Accounting = nil
	if json.Unmarshal([]byte(httpapi.JSONText(snapshot)), &result) != nil || result == nil {
		return nil, httpapi.NewError(503, "该扫描结果文件无法读取")
	}
	return s.publicSnapshot(result, id, snapshot.Revision)
}

func (s *Service) publicSnapshot(result object, id string, revision int64) (object, error) {
	owners, err := s.DB.owners()
	if err != nil {
		return nil, err
	}
	containers, ok := result["containers"].([]any)
	if !ok {
		return nil, httpapi.NewError(503, "该扫描结果文件无法读取")
	}
	raw, err := json.Marshal(containers)
	if err != nil {
		return nil, err
	}
	var rows []Container
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	ApplyContainerOwners(rows, owners)
	for i, v := range containers {
		c, ok := v.(map[string]any)
		if !ok {
			return nil, httpapi.NewError(503, "该扫描结果文件无法读取")
		}
		c["label_owner"] = c["owner"]
		c["owner"] = rows[i].Owner
	}
	delete(result, "incremental_accounting")
	result["revision"] = revision
	result["job_id"] = id
	return result, nil
}
