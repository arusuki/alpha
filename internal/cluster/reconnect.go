package cluster

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func (h *Control) reconnectNode(r *http.Request, user platform.User, id string) (int, any, error) {
	h.nodeMu.Lock()
	n, err := beginReconnect(h, user, id)
	if err == nil && n.Kind == "registry" {
		h.startRegistry(n)
	}
	h.nodeMu.Unlock()
	if err != nil {
		return 0, nil, err
	}
	if n.Kind == "registry" {
		return http.StatusAccepted, map[string]bool{"ok": true}, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var inventory Inventory
	if err := h.call(ctx, n, "GET", httpapi.InventoryPath, nil, user, &inventory); err != nil {
		return 0, nil, err
	}
	if err := h.links.replayWorker(r.Context(), n.ID); err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]bool{"ok": true}, nil
}

func beginReconnect(h *Control, user platform.User, id string) (Node, error) {
	if h.nodesClosed {
		return Node{}, httpapi.NewError(503, "总控正在关闭")
	}
	// Re-read under the mutation lock so a removed or edited registry cannot be
	// restarted with stale configuration.
	n, err := h.catalog.Get(id)
	if err != nil {
		return Node{}, err
	}
	if err := h.DB.Transaction(func(tx *sql.Tx) error {
		return platform.Audit(tx, user.Username, "cluster.node.reconnect", n.Name+" / "+n.ID)
	}); err != nil {
		return Node{}, err
	}
	return n, nil
}
