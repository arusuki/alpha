package containers

import (
	"context"
	"errors"
	"slices"
	"sync"
)

var errBusy = errors.New("容器管理正在执行其他操作，请稍后刷新或重试")

// Service commands can run alongside container operations. Only socket
// changes take a container reservation, and only for the affected container.
type operation struct {
	service    string
	paths      map[servicePath]bool
	settings   bool
	node       bool
	member     string
	containers []string
}

func (op *operation) conflicts(other *operation) bool {
	if op.service != "" || other.service != "" {
		if op.settings || other.settings || op.service == other.service {
			return true
		}
		for path := range op.paths {
			if other.paths[path] {
				return true
			}
		}
		return false
	}
	if op.node || other.node || op.member != "" && op.member == other.member {
		return true
	}
	for _, id := range op.containers {
		if slices.Contains(other.containers, id) {
			return true
		}
	}
	return false
}

type operations struct {
	mu              sync.Mutex
	active, waiting map[*operation]bool
	changed         chan struct{}
}

func (op *operation) blocked(by map[*operation]bool) bool {
	for other := range by {
		if op.conflicts(other) {
			return true
		}
	}
	return false
}

func (o *operations) try(op *operation) bool {
	return o.tryWithTargets(op, nil)
}

// Check the whole affected set on admission. Only op remains reserved
// during long Docker calls, so mounting must re-acquire each target.
func (o *operations) tryWithTargets(op *operation, targets []string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if op.blocked(o.active) || op.blocked(o.waiting) {
		return false
	}
	if len(targets) > 0 {
		probe := operation{containers: targets}
		if probe.blocked(o.active) || probe.blocked(o.waiting) {
			return false
		}
	}
	o.active[op] = true
	return true
}

// Imports and recovery reserve their targets while waiting for current users.
func (o *operations) wait(ctx context.Context, op *operation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.waiting[op] = true
	defer delete(o.waiting, op)
	for ctx.Err() == nil && op.blocked(o.active) {
		changed := o.changed
		o.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		o.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	o.active[op] = true
	return nil
}

func (o *operations) done(op *operation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.active, op)
	if len(o.waiting) > 0 {
		close(o.changed)
		o.changed = make(chan struct{})
	}
}
