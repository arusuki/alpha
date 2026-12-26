package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"project-alpha/internal/httpapi"
	link "project-alpha/internal/interconnect"
)

func TestDockerOutageKeepsManagedRecordsAndRedactsErrors(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	t.Setenv("PATH", t.TempDir())
	fail := func(context.Context, string, []string, string) (string, error) {
		return "", fmt.Errorf("permission denied: %s", permissionTestPassword)
	}
	for _, tc := range []struct {
		run  command
		want string
	}{
		{runDocker, "Docker CLI"},
		{fail, "套接字权限"},
	} {
		h.docker.run = tc.run
		status, body := call(h, "GET", httpapi.ContainersPath, "", admin)
		var overview struct {
			Error   string
			Managed []Record
		}
		if status != 200 || json.Unmarshal([]byte(body), &overview) != nil || len(overview.Managed) != 1 || overview.Managed[0].ID != f.c.ID || overview.Managed[0].Error != overview.Error || !strings.Contains(overview.Error, tc.want) || strings.Contains(body, permissionTestPassword) {
			t.Fatal(status, body)
		}
		status, body = call(h, "GET", "/api/containers/permissions", "", admin)
		var permissions permissionStatus
		if status != 200 || json.Unmarshal([]byte(body), &permissions) != nil || permissions.DockerAvailable || permissions.DockerError != overview.Error || strings.Contains(body, permissionTestPassword) {
			t.Fatal(status, body)
		}
		for _, service := range h.ServiceStatuses(t.Context()) {
			if service.State != "unknown" || service.Detail != overview.Error {
				t.Fatal("inconsistent service diagnosis", service)
			}
		}
	}
	h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
		if args[0] == "info" {
			return f.run(ctx, endpoint, args, input)
		}
		return fail(ctx, endpoint, args, input)
	}
	if status, body := call(h, "GET", httpapi.ContainersPath, "", admin); status != 200 || !strings.Contains(body, "无法核实原容器") || strings.Contains(body, permissionTestPassword) {
		t.Fatal(status, body)
	}
}

func TestUnmappedAccountSkipsWritesButChecksDocker(t *testing.T) {
	h, _, cfg := fixture(t)
	before := time.Unix(1, 0)
	if err := os.Chtimes(cfg.BaseDir, before, before); err != nil {
		t.Fatal(err)
	}
	status := h.permissions.status(t.Context(), cfg, 1005, nil)
	if status.UID != 1005 || status.Username == "" || !status.DockerAvailable || status.DirectoryWrite || status.GroupError == "" || !strings.Contains(status.DirectoryError, "跳过") || !strings.Contains(status.SudoError, "getent passwd 1005") {
		t.Fatal(status)
	}
	if info, err := os.Stat(cfg.BaseDir); err != nil || !info.ModTime().Equal(before) {
		t.Fatal("directory touched without a resolved user", err)
	}
}

// Run the compiled test binary as a numeric UID absent from the container's
// passwd database to exercise the real HTTP and NSS lookup path.
func TestUnmappedWorkerPermissions(t *testing.T) {
	uid := strconv.Itoa(os.Geteuid())
	if _, err := user.LookupId(uid); err == nil {
		t.Skip("requires an unmapped UID")
	}
	h, _, cfg := fixture(t)
	t.Setenv("PATH", t.TempDir())
	h.docker.run = runDocker
	for _, path := range []string{httpapi.ContainersPath, "/api/containers/permissions"} {
		status, body := call(h, "GET", path, "", admin)
		if status != 200 || !strings.Contains(body, "Docker CLI") || strings.Contains(body, "executable file not found") {
			t.Fatal(path, status, body)
		}
		if path == "/api/containers/permissions" && (!strings.Contains(body, "getent passwd "+uid) || !strings.Contains(body, "跳过写入检查")) {
			t.Fatal(body)
		}
	}
	for _, action := range []string{"directory", "docker_group"} {
		request := httpapi.JSONText(map[string]string{
			"action": action, "base_dir": cfg.BaseDir, "endpoint": cfg.Endpoint, "sudo_password": permissionTestPassword,
		})
		status, body := call(h, "POST", "/api/containers/permissions", request, admin)
		if status != 409 || !strings.Contains(body, "getent passwd "+uid) || strings.Contains(body, permissionTestPassword) {
			t.Fatal(status, body)
		}
	}
	var started bool
	if err := h.db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM audit WHERE action='container.permissions.start')").Scan(&started); err != nil || started {
		t.Fatal("attempted a repair for an unmapped account", started, err)
	}
}

func TestMissingWorkerCommands(t *testing.T) {
	h, _, cfg := fixture(t)
	t.Setenv("PATH", t.TempDir())
	h.docker.run = runDocker
	want := dockerUnavailable(exec.ErrNotFound)
	if _, err := runServiceDocker(t.Context(), cfg.Endpoint, []string{"exec", "test"}, permissionTestPassword); !errors.Is(err, exec.ErrNotFound) || err.Error() != want {
		t.Error("service Docker", err)
	}
	if status, body := call(h, "POST", servicesPath+"/tetragon/start", "", admin); status != 409 || body != want {
		t.Error("service action", status, body)
	}
	c := emptyLinkConfig()
	if _, err := h.db.SQL.Exec("INSERT INTO service_identity VALUES(1,'worker',?)", c.Node); err != nil {
		t.Fatal(err)
	}
	req := link.Request{Operation: "check", Config: c}
	_, err := runLinkHelper(t.Context(), req)
	if !errors.Is(err, exec.ErrNotFound) || !strings.Contains(err.Error(), "sudo") || !strings.Contains(err.Error(), "PATH") || strings.Contains(err.Error(), "exec:") {
		t.Error("link helper", err)
	}
	if status, body := call(h, "POST", link.WorkerPath, httpapi.JSONText(req), admin); status != 409 || err == nil || body != err.Error() {
		t.Error("link check", status, body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := runLinkHelper(ctx, req); !errors.Is(err, context.Canceled) {
		t.Error("canceled helper", err)
	}
}

func TestDockerExecFailureKeepsCauseAndRedactsInput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := "#!/bin/sh\nread -r secret\necho \"$secret\" >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := runServiceDocker(t.Context(), "unix:///test.sock", []string{"exec", "test"}, permissionTestPassword+"\n")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 || strings.Contains(err.Error(), permissionTestPassword) || strings.Contains(err.Error(), "Docker CLI") {
		t.Fatal("failed to distinguish a command exit from a lookup failure or leaked input")
	}
}
