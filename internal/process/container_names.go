package process

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"

	"project-alpha/internal/platform"
)

// Docker names are independent of disk scans. Cache the inexpensive list across
// readers so each browser's process polling does not spawn a Docker command.
type containerNames struct {
	mu         sync.Mutex
	host       string
	epoch      uint64
	endpoint   func() (string, error)
	refreshing bool
	next       time.Time
	values     map[string]string
	read       func(context.Context, string) (map[string]string, error)
}

func readDockerNames(ctx context.Context, endpoint string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "--host", endpoint, "ps", "-a", "--no-trunc", "--format", "{{.ID}}\t{{.Names}}")
	cmd.Env = platform.DockerEnv()
	cmd.WaitDelay = 100 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			names[fields[0]] = fields[1]
		}
	}
	return names, nil
}

// Published maps are immutable. Readers never wait for a Docker refresh.
func (n *containerNames) snapshot(ctx context.Context) map[string]string {
	host, err := n.endpoint()
	n.mu.Lock()
	if err != nil || n.host != host {
		n.host, n.values, n.next, n.refreshing = host, nil, time.Time{}, false
		n.epoch++
	}
	current := n.values
	if err != nil || n.refreshing || ctx.Err() != nil || time.Now().Before(n.next) {
		n.mu.Unlock()
		return current
	}
	epoch := n.epoch
	n.refreshing = true
	n.mu.Unlock()

	names, err := n.read(ctx, host)
	active, checkErr := n.endpoint()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.epoch != epoch {
		return nil
	}
	n.refreshing = false
	if checkErr != nil || active != host {
		n.values, n.next = nil, time.Time{}
		return nil
	}
	if err == nil && ctx.Err() == nil {
		n.values = names
		n.next = time.Now().Add(30 * time.Second)
	}
	return n.values
}

func (n *containerNames) apply(ctx context.Context, containers []*Container) {
	names := n.snapshot(ctx)
	for _, container := range containers {
		id := container.ID
		if _, value, ok := strings.Cut(id, "://"); ok {
			id = value
		}
		if name := names[id]; name != "" {
			container.Name = name
			continue
		}
		// Tetragon can report a truncated Docker ID. Never guess if that prefix
		// identifies more than one container, even when their names coincide.
		name, matches := "", 0
		if len(id) < 12 {
			continue
		}
		for full, candidate := range names {
			if strings.HasPrefix(full, id) {
				name, matches = candidate, matches+1
			}
		}
		if matches == 1 {
			container.Name = name
		}
	}
}
