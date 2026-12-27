package cluster

import (
	"context"

	"project-alpha/internal/registry"
)

type registryLink struct {
	cancel     context.CancelFunc
	done       chan struct{}
	connection registry.Link
}

func (h *Control) initRegistryLinks(nodes []Node) {
	h.registryLinks = make(map[string]*registryLink)
	for _, n := range nodes {
		if n.Kind == "registry" {
			h.connectRegistry(n)
		}
	}
}

// Node mutations and shutdown hold nodeMu.
func (h *Control) startRegistry(n Node) {
	h.stopRegistry(n.ID)
	h.failedTokens.Store(n.ID, struct{}{})
	h.connectRegistry(n)
}

func (h *Control) connectRegistry(n Node) {
	ctx, cancel := context.WithCancel(context.Background())
	link := &registryLink{
		cancel: cancel, done: make(chan struct{}),
		connection: registry.Link{Address: n.URL, Token: n.Token, ControlID: h.identity, RegistryID: n.ID},
	}
	h.registryMu.Lock()
	h.registryLinks[n.ID] = link
	h.registryMu.Unlock()
	go func() {
		defer close(link.done)
		link.connection.Connect(ctx, h.RegistryDispatch, h.wakeReleaseDelivery)
	}()
}

func (h *Control) stopRegistry(id string) {
	h.registryMu.Lock()
	link := h.registryLinks[id]
	delete(h.registryLinks, id)
	h.registryMu.Unlock()
	if link != nil {
		link.cancel()
		<-link.done
	}
}

func (h *Control) registryStatus(id string) registry.LinkStatus {
	h.registryMu.Lock()
	link := h.registryLinks[id]
	h.registryMu.Unlock()
	if link == nil {
		return registry.LinkStatus{State: "disconnected"}
	}
	return link.connection.Status()
}

func (h *Control) closeRegistryLinks() {
	h.nodeMu.Lock()
	defer h.nodeMu.Unlock()
	h.nodesClosed = true
	h.registryMu.Lock()
	ids := make([]string, 0, len(h.registryLinks))
	for id, link := range h.registryLinks {
		ids = append(ids, id)
		link.cancel()
	}
	h.registryMu.Unlock()
	for _, id := range ids {
		h.stopRegistry(id)
	}
}
