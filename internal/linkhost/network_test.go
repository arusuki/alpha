//go:build linux

package linkhost

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	link "project-alpha/internal/interconnect"
)

func TestEndpointNetworkReturnsRemovalError(t *testing.T) {
	found := false
	for _, dir := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		if st, err := os.Stat(filepath.Join(dir, "docker")); err == nil && st.Mode().IsRegular() {
			found = true
		}
	}
	if !found {
		t.Skip("Docker CLI is needed to exercise the helper against a mock daemon")
	}
	e := link.Endpoint{Ref: link.Ref{Node: strings.Repeat("a", 32), Container: strings.Repeat("b", 64)}, IP: netip.MustParseAddr("10.240.0.2")}
	n := network{ID: strings.Repeat("c", 64), Name: e.Network(), Driver: "bridge", Labels: map[string]string{ownerLabel: e.Node, idLabel: e.Container}, Options: map[string]string{
		"com.docker.network.bridge.name":              e.Bridge(),
		"com.docker.network.bridge.gateway_mode_ipv4": "routed",
	}}
	n.IPAM.Config = append(n.IPAM.Config, struct{ Subnet, Gateway string }{e.Subnet().String(), e.Subnet().Addr().Next().String()})
	var removed atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if strings.HasPrefix(path, "/v") {
			_, rest, _ := strings.Cut(path[1:], "/")
			path = "/" + rest
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.52")
			w.WriteHeader(http.StatusOK)
		case path == "/networks":
			json.NewEncoder(w).Encode([]network{n})
		case path == "/containers/json":
			json.NewEncoder(w).Encode([]any{})
		case path == "/networks/"+n.ID && r.Method == http.MethodDelete:
			removed.Store(true)
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"message": "network removal rejected"})
		case path == "/networks/"+n.ID:
			json.NewEncoder(w).Encode(n)
		default:
			t.Errorf("unexpected Docker request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	server.Listener.Close()
	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := host{exec: hostExec{install: installation{Worker: e.Node, Socket: socket}}}
	_, err = h.endpointNetwork(ctx, e, true)
	if !removed.Load() || err == nil || !strings.Contains(err.Error(), "network removal rejected") {
		t.Fatalf("removal error lost: attempted=%v, err=%v", removed.Load(), err)
	}
}
