package containers

import (
	"context"
	"errors"
	"slices"
	"sync"
)

var errBusy = errors.New("容器管理正在执行其他操作，请稍后刷新或重试")

// A node-wide operation needs stable ports, ownership and service mounts.
type operation struct {
	node       bool
	member     string
	containers []string
}

func (op *operation) conflicts(other *operation) bool {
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
	o.mu.Lock()
	defer o.mu.Unlock()
	if op.blocked(o.active) || op.blocked(o.waiting) {
		return false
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
