package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"project-alpha/internal/platform"
)

type measurementKey struct{ session, alias, path string }

type workspaceMeasurement struct {
	key  measurementKey
	data object
	err  error
}

// Keep one scan in flight per node. Browsers looking at different aliases
// can retrieve their own completed measurements without evicting each other.
type workspaceMeasurements struct {
	mu      sync.Mutex
	running *measurementKey
	recent  []workspaceMeasurement
}

func (m *workspaceMeasurements) attach(node *nodeWorkspace, key measurementKey, start bool, result object) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.recent {
		if entry.key != key {
			continue
		}
		if entry.err != nil {
			result["measurement_error"] = entry.err.Error()
		} else {
			result["measurement"] = entry.data
		}
		break
	}
	if m.running != nil {
		result["measuring"] = *m.running == key
		result["busy"] = *m.running != key
		return
	}
	if !start {
		return
	}
	m.running = &key
	result["measuring"] = true
	delete(result, "measurement_error")
	go m.measure(node, key)
}

func (m *workspaceMeasurements) measure(node *nodeWorkspace, key measurementKey) {
	args := []string{"--host", opsEndpoint, "exec", key.session, opsHelper, "workspace-helper", "measure", key.alias, key.path, "0"}
	out, err := node.run(context.Background(), args, 130)
	var data object
	if err == nil {
		err = json.Unmarshal([]byte(out), &data)
		if err == nil && data == nil {
			err = fmt.Errorf("目录统计结果为空")
		}
		if err == nil {
			data["observed_at"] = platform.Now()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running = nil
	recent := []workspaceMeasurement{{key, data, err}}
	for _, entry := range m.recent {
		if entry.key.session == key.session && entry.key != key && len(recent) < 8 {
			recent = append(recent, entry)
		}
	}
	m.recent = recent
}
