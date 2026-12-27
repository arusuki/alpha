package registry

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"project-alpha/internal/platform"
	"project-alpha/internal/updates"

	"golang.org/x/net/websocket"
)

func startLink(t *testing.T, address, token, id, registryID string, dispatch Dispatch) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		link := Link{Address: address, Token: token, ControlID: id, RegistryID: registryID}
		link.Connect(ctx, dispatch, nil)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func awaitLink(t *testing.T, hub *Hub) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := hub.Call(ctx, Request{Action: "ping"})
		cancel()
		if err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("control did not establish outbound link")
}

func TestRegistryPinsFirstAuthenticatedControlAcrossRestart(t *testing.T) {
	directory := t.TempDir()
	db, err := platform.OpenDatabase(directory, Initialize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	if _, err = db.CheckMode("registry"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.CheckMode("control"); err == nil {
		t.Fatal("registry accepted control mode")
	}
	registryID, err := db.CheckMode("registry")
	if err != nil {
		t.Fatal(err)
	}
	token, id := strings.Repeat("s", 64), strings.Repeat("a", 32)
	server := NewServer(db, "Abcd1234", token, nil, false)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	t.Cleanup(server.Hub.Close)
	dial := func(secret, identity, target, proto string) error {
		endpoint, _ := Endpoint(httpServer.URL)
		config, _ := websocket.NewConfig(endpoint, httpServer.URL)
		config.Protocol = []string{proto}
		config.Header.Set("Authorization", "Bearer "+secret)
		config.Header.Set("X-Alpha-Control", identity)
		config.Header.Set("X-Alpha-Registry", target)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, err := config.DialContext(ctx)
		if conn != nil {
			conn.Close()
		}
		return err
	}
	if err = dial("wrong", id, registryID, protocol); err == nil {
		t.Fatal("unauthenticated control accepted")
	}
	if err = dial(token, id, registryID, "old-protocol"); err == nil {
		t.Fatal("wrong protocol accepted")
	}
	if err = dial(token, id, strings.Repeat("f", 32), protocol); err == nil {
		t.Fatal("unexpected registry instance accepted")
	}
	var count int
	if err = db.SQL.QueryRow("SELECT count(*) FROM registry_control").Scan(&count); err != nil || count != 0 {
		t.Fatalf("invalid handshake pinned control: %d %v", count, err)
	}
	stop := startLink(t, httpServer.URL, token, id, registryID, func(context.Context, Request) (any, error) { return map[string]bool{"ok": true}, nil })
	awaitLink(t, server.Hub)
	if err = dial(token, strings.Repeat("b", 32), registryID, protocol); err == nil {
		t.Fatal("another authenticated control replaced binding")
	}
	awaitLink(t, server.Hub)
	stop()
	server.Hub.Close()
	httpServer.Close()
	db.SQL.Close()
	db, err = platform.OpenDatabase(directory, Initialize)
	if err != nil {
		t.Fatal(err)
	}
	if err = bindControl(db, strings.Repeat("b", 32)); err == nil {
		t.Fatal("restart forgot control binding")
	}
	server = NewServer(db, "Abcd1234", token, nil, false)
	httpServer = httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	t.Cleanup(server.Hub.Close)
	startLink(t, httpServer.URL, token, id, registryID, func(context.Context, Request) (any, error) { return nil, nil })
	awaitLink(t, server.Hub)
}

func TestRegistryEndpointRejectsPublicPlaintextAndCredentials(t *testing.T) {
	for _, value := range []string{"http://registry.example.com", "https://user:pass@registry.example.com", "https://registry.example.com/other", "https://registry.example.com?token=x", "wss://registry.example.com"} {
		if _, err := Endpoint(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"https://registry.example.com", "http://127.0.0.1:1234"} {
		if _, err := Endpoint(value); err != nil {
			t.Errorf("rejected %q: %v", value, err)
		}
	}
}

func TestStableLinkRejectsOnlyIncompatibleBusinessRequests(t *testing.T) {
	calls := make(chan string, 2)
	server := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		requests := []Request{{ID: strings.Repeat("a", 32), Action: "ping", Protocol: 999}, {ID: strings.Repeat("b", 32), Action: "release.v1", Protocol: 999}, {ID: strings.Repeat("c", 32), Action: "validate", Protocol: 999}}
		for _, req := range requests {
			if err := websocket.JSON.Send(conn, req); err != nil {
				return
			}
			var res Response
			if err := websocket.JSON.Receive(conn, &res); err != nil {
				return
			}
			want := 200
			if req.Action == "validate" {
				want = 409
			}
			if res.Status != want {
				calls <- "wrong-status"
				return
			}
		}
		calls <- "done"
	}))
	defer server.Close()
	config, _ := websocket.NewConfig("ws"+strings.TrimPrefix(server.URL, "http"), server.URL)
	conn, err := config.DialContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var link Link
	var heartbeats int
	var firstSeen float64
	link.serveControl(context.Background(), conn, func(_ context.Context, r Request) (any, error) {
		calls <- r.Action
		return map[string]bool{"accepted": true}, nil
	}, func() {
		heartbeats++
		firstSeen = link.Status().LastSeen
	})
	if heartbeats != 1 || firstSeen == 0 || link.Status().LastSeen <= firstSeen {
		t.Fatalf("ordinary RPCs must only advance LastSeen: heartbeats=%d, first=%v status=%+v", heartbeats, firstSeen, link.Status())
	}
	for _, want := range []string{"release.v1", "done"} {
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("missing stable protocol response")
		}
	}
}

func TestForwardReleaseRetriesOnlyUnacknowledgedNotice(t *testing.T) {
	manager, err := updates.New(t.TempDir(), "registry", strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	for _, id := range []string{"first", "next"} {
		if err := manager.Receive(updates.Release{Delivery: id, Repo: "arusuki/alpha", Tag: "v0.3.2", Published: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		for i, id := range []string{"first", "first", "next"} {
			var req Request
			if err := websocket.JSON.Receive(conn, &req); err != nil {
				t.Error(err)
				return
			}
			var notice updates.Release
			if req.Action != "release.v1" || req.Protocol != Protocol || json.Unmarshal(req.Body, &notice) != nil || notice.Delivery != id {
				t.Errorf("delivery %d: %+v", i, req)
				return
			}
			response := Response{ID: req.ID, Status: 200}
			if i == 0 {
				response.Status = 503
				response.Error = "busy"
			}
			if err := websocket.JSON.Send(conn, response); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	defer server.Close()
	config, err := websocket.NewConfig("ws"+strings.TrimPrefix(server.URL, "http"), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := config.DialContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p := peer{conn: conn, gate: make(chan struct{}, 1), done: make(chan struct{})}
	defer p.close()
	p.forwardRelease(manager)
	if pending := manager.Pending(); pending == nil || pending.Delivery != "first" || manager.Health()["delivery_error"] == "" {
		t.Fatal("delivery failure lost", pending, manager.Health())
	}
	p.forwardRelease(manager)
	if pending := manager.Pending(); pending == nil || pending.Delivery != "next" || manager.Health()["delivery_error"] != "" {
		t.Fatal("retry advanced the wrong notice", pending, manager.Health())
	}
	p.forwardRelease(manager)
	if pending := manager.Pending(); pending != nil {
		t.Fatal("acknowledged notice remained pending", pending)
	}
}
