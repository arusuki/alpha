package containers

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
)

func TestRootlessControlSocketUsesServiceConfig(t *testing.T) {
	db := newServiceFixture(t).handler.db
	cfg := serviceConfigDefault(rootlessService)
	if got, err := RootlessControlSocket(db); err != nil || got != cfg.ControlSocket {
		t.Fatal(got, err)
	}
	cfg.ControlSocket = "/run/custom/control.sock"
	if err := cfg.save(db, rootlessService, "admin"); err != nil {
		t.Fatal(err)
	}
	if got, err := RootlessControlSocket(db); err != nil || got != cfg.ControlSocket {
		t.Fatal(got, err)
	}
	for _, stmt := range []string{"UPDATE node_service_settings SET config='{}'", "DROP TABLE node_service_settings"} {
		if _, err := db.SQL.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		if got, err := RootlessControlSocket(db); err == nil || got != "" {
			t.Fatal("invalid service configuration selected a socket", got, err)
		}
	}
}

func TestRootlessUnsupportedCommand(t *testing.T) {
	s := newServiceFixture(t)
	if code, out := s.configure(t, "alice"); code != 200 {
		t.Fatal(code, out)
	}
	socket := t.TempDir() + "/control.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/_rootless/control" || r.URL.Query().Get("command") != "bindings" || r.URL.Query().Get("service") != rootlessService {
			t.Error("unexpected control request")
			http.Error(w, "unexpected request", 500)
			return
		}
		http.Error(w, "未知命令：bindings", http.StatusBadRequest)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	s.handler.services.readControl = func(ctx context.Context, _ ServiceConfig, cmd string) (string, error) {
		return readServiceControl(ctx, ServiceConfig{ControlSocket: socket}, cmd)
	}
	code, out := call(s.handler, "GET", servicesPath, "", admin)
	if code != 200 || !strings.Contains(out, "重新构建并部署 rootless-docker") || !strings.Contains(out, socket) || !strings.Contains(out, "未知命令：bindings") || strings.Contains(out, `"state":"mounted"`) {
		t.Fatal(code, out)
	}
	// Failed verification must never revoke access or discard the journal.
	if code, out = s.configure(t); code == 200 || !strings.Contains(out, "重新构建并部署") {
		t.Fatal(code, out)
	}
	c, err := serviceConfig(s.handler.db, rootlessService)
	if err != nil || len(c.Users) != 1 || c.Users[0] != "alice" {
		t.Fatal(c, err)
	}
	mounts, err := s.handler.services.serviceMounts()
	if err != nil || len(mounts) != 1 || mounts[0].Owner != "alice" || s.handler.services.checkServiceMounts(s.docker.c.ID) == nil {
		t.Fatal("lost mount protection", mounts, err)
	}
}

func TestRootlessOtherControlError(t *testing.T) {
	socket := t.TempDir() + "/control.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "请求格式无效", http.StatusBadRequest)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	_, err = readServiceControl(context.Background(), ServiceConfig{ControlSocket: socket}, "bindings")
	if err == nil || err.Error() != "服务管理请求失败（400）：请求格式无效" {
		t.Fatal("unrelated error misreported as unsupported command", err)
	}
}

func TestServiceControlRejectsTruncatedSuccess(t *testing.T) {
	socket := t.TempDir() + "/control.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{}" + strings.Repeat(" ", 4<<20)))
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	_, err = readServiceControl(t.Context(), ServiceConfig{ControlSocket: socket}, "status")
	if err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatal("oversized response accepted", err)
	}
}
