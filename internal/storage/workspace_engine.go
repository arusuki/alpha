package storage

import (
	"context"
	"errors"
	"strings"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

// Keep every command, including cleanup, on the socket used to create the helper.
type workspaceEngine struct {
	node             *nodeWorkspace
	endpoint, daemon string
}

func (e workspaceEngine) docker(ctx context.Context, args ...string) (string, error) {
	return e.node.run(ctx, append([]string{"--host", e.endpoint}, args...), 15)
}

func (e workspaceEngine) identity(ctx context.Context) (string, error) {
	raw, err := e.docker(ctx, "info", "--format", "{{.ID}}")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(raw)
	if id == "" || strings.ContainsAny(id, " \t\r\n") {
		return "", errors.New("无法确认 Docker daemon 身份")
	}
	return id, nil
}

func (e workspaceEngine) verifyDaemon(ctx context.Context) error {
	id, err := e.identity(ctx)
	if err != nil {
		return err
	}
	if id != e.daemon {
		return errors.New("Docker daemon 身份已变化")
	}
	return nil
}

func (e workspaceEngine) verify(ctx context.Context) error {
	if err := e.verifyDaemon(ctx); err != nil {
		return err
	}
	endpoint, err := platform.ContainerEndpoint(e.node.db)
	if err != nil {
		return err
	}
	if endpoint != e.endpoint {
		return errors.New("节点 Docker 端点已切换")
	}
	return ctx.Err()
}

func (e workspaceEngine) remove(ctx context.Context, id string) error {
	if err := e.verifyDaemon(ctx); err != nil {
		return err
	}
	_, err := e.docker(ctx, "rm", "-f", id)
	return err
}

func (h *Handler) ContainerSettingsChanged() {
	select {
	case h.workspaceNode.reconcile <- struct{}{}:
	default:
	}
}

func (h *Handler) bindWorkspace(ctx context.Context, actor string) (workspaceEngine, error) {
	node := &h.workspaceNode
	endpoint, err := platform.ContainerEndpoint(node.db)
	if err != nil {
		return workspaceEngine{}, err
	}
	current := node.current.Load()
	if current != nil && current.engine.endpoint != endpoint {
		err := h.stopWorkspace(ctx, actor, current)
		node.indexes.forgetSources()
		if err != nil {
			return workspaceEngine{}, err
		}
		current = nil
	}
	engine := workspaceEngine{node: node, endpoint: endpoint}
	engine.daemon, err = engine.identity(ctx)
	if err != nil {
		return workspaceEngine{}, err
	}
	if current != nil && current.engine.daemon != engine.daemon {
		node.current.Store(nil)
		if conn := node.indexes.detach(); conn != nil {
			conn.Close()
		}
		node.indexes.forgetSources()
	}
	return engine, nil
}

func (pool *workerIndexes) forgetSources() {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.sources = nil
	pool.tracking = false
}

func (s *workspaceSession) check(ctx context.Context) error {
	if err := s.engine.verify(ctx); err != nil {
		return httpapi.NewError(409, "无法复核节点采集会话："+err.Error())
	}
	if !s.engine.node.indexes.connected(s.Session) {
		return httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	return nil
}
