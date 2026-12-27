package storage

import (
	"context"
	"log"
	"time"

	"project-alpha/internal/httpapi"
)

// Only the slot is protected by lifecycle. Each waiter must check its own
// session and plan after the preceding operation finishes.
func (node *nodeWorkspace) acquireLifecycle(ctx context.Context) (context.Context, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node.lifecycle.Lock()
		if node.closed != nil {
			node.lifecycle.Unlock()
			return nil, httpapi.NewError(503, "节点采集服务已关闭")
		}
		done := node.busy
		if done == nil {
			ctx, cancel := context.WithCancel(ctx)
			node.busy, node.opCancel = make(chan struct{}), cancel
			node.lifecycle.Unlock()
			return ctx, nil
		}
		node.lifecycle.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (node *nodeWorkspace) releaseLifecycle() {
	node.lifecycle.Lock()
	cancel := node.opCancel
	close(node.busy)
	node.busy, node.opCancel = nil, nil
	node.lifecycle.Unlock()
	cancel()
}

// Start reconnects the shared process. Configured workers start accounting
// immediately, even before a browser opens the storage page.
func (h *Handler) Start(parent context.Context, report func(bool, error)) {
	node := &h.workspaceNode
	node.lifecycle.Lock()
	if node.closed != nil || node.stopped != nil {
		node.lifecycle.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	stopped := make(chan struct{})
	node.cancel, node.stopped = cancel, stopped
	node.lifecycle.Unlock()

	go func() {
		defer close(stopped)
		backoff := time.Second
		for ctx.Err() == nil {
			_, _, err := h.manageWorkspace(ctx, "worker", workspaceRequest{Action: "start"})
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				report(false, err)
				log.Printf("节点只读运维容器暂不可用：%v", err)
			} else if done := node.indexes.done(); done != nil {
				since := time.Now()
				report(true, nil)
				select {
				case <-ctx.Done():
					return
				case <-node.reconcile:
					backoff = time.Second
					continue
				case <-done:
					report(false, nil)
				}
				if time.Since(since) >= time.Minute {
					backoff = time.Second
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-node.reconcile:
				backoff = time.Second
				continue
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, time.Minute)
		}
	}()
}

func (h *Handler) Close() {
	node := &h.workspaceNode
	node.lifecycle.Lock()
	if done := node.closed; done != nil {
		node.lifecycle.Unlock()
		<-done
		return
	}
	node.closed = make(chan struct{})
	cancel, stopped := node.cancel, node.stopped
	opCancel, busy := node.opCancel, node.busy
	node.lifecycle.Unlock()
	defer close(node.closed)

	if cancel != nil {
		cancel()
	}
	if opCancel != nil {
		opCancel()
		<-busy
	}
	if stopped != nil {
		<-stopped
	}

	if s := node.current.Load(); s != nil && node.indexes.connected(s.Session) {
		if err := h.stopWorkspace(context.Background(), "worker", s); err != nil {
			log.Printf("关闭采集容器：%v", err)
		}
	} else {
		node.current.Store(nil)
		if conn := node.indexes.detach(); conn != nil {
			conn.Close()
		}
	}
	node.indexes.wg.Wait()
}
