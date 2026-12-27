package containers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"project-alpha/internal/httpapi"
)

// Block only the external effect. Other requests must complete before it returns.
func whileBlocked(t *testing.T, run func(block func()) (int, string), check func()) (int, string) {
	t.Helper()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var status int
	var body string
	go func() {
		defer close(done)
		status, body = run(func() {
			close(started)
			<-release
		})
	}()
	func() {
		defer func() {
			close(release)
			<-done
		}()
		select {
		case <-started:
		case <-done:
			t.Fatalf("request finished before reaching external operation: %d %s", status, body)
		case <-time.After(5 * time.Second):
			t.Fatal("external operation did not start")
		}
		check()
	}()
	return status, body
}

func expectBusy(t *testing.T, h *Handler, method, path, body string) {
	t.Helper()
	want := http.StatusConflict
	if strings.HasPrefix(path, httpapi.MemberContainerPrefix) && method != "POST" {
		want = http.StatusLocked
	}
	if status, text := call(h, method, path, body, admin); status != want || text != errBusy.Error() {
		t.Errorf("%s %s: expected busy conflict, got %d %s", method, path, status, text)
	}
}

func addSecondContainer(t *testing.T, h *Handler, first *fakeDocker) (*fakeDocker, Config) {
	t.Helper()
	bob := &fakeDocker{c: first.c, daemonID: first.daemonID}
	bob.c.ID, bob.c.Name = strings.Repeat("c", 64), "/bob"
	run := h.docker.run
	h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
		if args[len(args)-1] == bob.c.ID {
			return bob.run(ctx, endpoint, args, input)
		}
		return run(ctx, endpoint, args, input)
	}
	config, err := loadConfig(h.db)
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.docker.inspect(t.Context(), config.Endpoint, bob.c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveManaged(h.db, Record{ID: c.ID, Name: "bob", Owner: "bob", Endpoint: config.Endpoint, Daemon: bob.daemonID, Fingerprint: c.Fingerprint(), Initialized: true}, "admin", ""); err != nil {
		t.Fatal(err)
	}

	return bob, config
}

func TestRestartReservesOnlyItsContainerThroughMount(t *testing.T) {
	s := newServiceFixture(t)
	h := s.handler
	cfg := serviceConfigDefault(rootlessService)
	cfg.Users = []string{"alice"}
	if err := cfg.save(h.db, rootlessService, "admin"); err != nil {
		t.Fatal(err)
	}

	bob, config := addSecondContainer(t, h, s.docker)
	alice := httpapi.ContainersPath + "/" + s.docker.c.ID
	member := httpapi.MemberContainerPrefix + strings.Repeat("f", 32)
	control := h.services.writeControl
	status, body := whileBlocked(t, func(block func()) (int, string) {
		h.services.writeControl = func(ctx context.Context, c ServiceConfig, args []string) (string, error) {
			if args[0] == "add" {
				block()
				return "", errors.New("mount failed")
			}
			return control(ctx, c, args)
		}
		return call(h, "POST", alice+"/restart", "{}", admin)
	}, func() {
		for _, path := range []string{httpapi.ContainersPath, httpapi.ContainersPath + "/candidates", httpapi.ContainersPath + "/settings", servicesPath} {
			if code, text := call(h, "GET", path, "", admin); code != 200 {
				t.Errorf("GET %s: %d %s", path, code, text)
			}
		}
		for _, action := range []string{"stop", "restart", "release", "delete", "initialize"} {
			expectBusy(t, h, "POST", alice+"/"+action, `{"confirm":"alice"}`)
		}
		expectBusy(t, h, "POST", member+"/password", `{"username":"alice","password":"New-password-123"}`)
		if code, body := memberCall(h, "PUT", strings.Repeat("e", 32)); code != http.StatusLocked || body != errBusy.Error() {
			t.Fatal(code, body)
		}
		expectBusy(t, h, "PATCH", member, `{"username":"alice"}`)
		expectBusy(t, h, "DELETE", member, `{"username":"alice"}`)
		expectBusy(t, h, "POST", servicesPath+"/rootless-docker/stop", "{}")
		expectBusy(t, h, "PUT", httpapi.ContainersPath+"/settings", httpapi.JSONText(config))
		if err := h.ReconcileServices(t.Context()); err == nil {
			t.Error("full reconciliation raced attachment")
		}
		if code, text := call(h, "POST", httpapi.ContainersPath+"/"+bob.c.ID+"/stop", "{}", admin); code != 200 || bob.c.State.Running {
			t.Errorf("unrelated container blocked: %d %s", code, text)
		}
	})
	if status != 200 || !strings.Contains(body, "mount failed") {
		t.Fatal(status, body)
	}
	h.services.writeControl = control
	if err := h.ReconcileServices(t.Context()); err != nil || len(s.bindings) != 1 {
		t.Fatal("failed reservation was not released", err, s.bindings)
	}
}

func TestPasswordResetBlocksOwnerChangeAndLifecycle(t *testing.T) {
	h, f, _ := fixture(t)
	adopt(t, h)
	if _, err := h.db.SQL.Exec("UPDATE owners SET owner='alice'"); err != nil {
		t.Fatal(err)
	}
	path := httpapi.MemberContainerPrefix + strings.Repeat("b", 32)
	run := h.docker.run
	status, body := whileBlocked(t, func(block func()) (int, string) {
		h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
			if args[0] == "exec" {
				block()
			}
			return run(ctx, endpoint, args, input)
		}
		return call(h, "POST", path+"/password", `{"username":"alice","password":"New-password-123"}`, admin)
	}, func() {
		expectBusy(t, h, "PUT", httpapi.OwnersPath, `{"container_id":"`+f.c.ID+`","owner":"bob"}`)
		expectBusy(t, h, "POST", httpapi.ContainersPath+"/"+f.c.ID+"/stop", "{}")
		expectBusy(t, h, "DELETE", path, `{"username":"alice"}`)
	})
	if status != 200 || !strings.Contains(body, `"updated":1`) {
		t.Fatal(status, body)
	}
	h.docker.run = run
	if code, text := call(h, "POST", httpapi.ContainersPath+"/"+f.c.ID+"/stop", "{}", admin); code != 200 {
		t.Fatal(code, text)
	}
}

func TestCreateReservesPortsAndSettingsButAllowsQueries(t *testing.T) {
	h, f, cfg := fixture(t)
	f.absent = true
	run := h.docker.run
	status, body := whileBlocked(t, func(block func()) (int, string) {
		h.docker.run = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
			if args[0] == "create" {
				block()
				return "", errors.New("create failed")
			}
			return run(ctx, endpoint, args, input)
		}
		return call(h, "POST", httpapi.ContainersPath, `{"name":"bob","owner":"bob"}`, admin)
	}, func() {
		expectBusy(t, h, "POST", httpapi.ContainersPath, `{"name":"carol","owner":"carol"}`)
		expectBusy(t, h, "PUT", httpapi.ContainersPath+"/settings", httpapi.JSONText(cfg))
		if code, text := call(h, "GET", httpapi.ContainersPath, "", admin); code != 200 {
			t.Error(code, text)
		}
	})
	if status != 409 || !strings.Contains(body, "create failed") {
		t.Fatal(status, body)
	}
	if code, text := call(h, "PUT", httpapi.ContainersPath+"/settings", httpapi.JSONText(cfg), admin); code != 200 {
		t.Fatal(code, text)
	}
}

func TestWaitingRecoveryReservesOnlyItsEndpoints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHandler(nil)
		a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
		first, second, third := &operation{containers: []string{a}}, &operation{containers: []string{b}}, &operation{containers: []string{c}}
		node := &operation{node: true}
		recovery := &operation{containers: []string{a, b}}
		if !h.ops.try(first) {
			t.Fatal("could not start initial operation")
		}
		started := make(chan struct{})
		go func() {
			if err := h.ops.wait(t.Context(), recovery); err != nil {
				t.Error(err)
				return
			}
			close(started)
			h.ops.done(recovery)
		}()
		synctest.Wait()
		select {
		case <-started:
			t.Fatal("recovery raced an active endpoint")
		default:
		}
		if h.ops.try(second) || h.ops.try(node) || !h.ops.try(third) {
			t.Fatal("wrong conflict set while waiting for recovery")
		}
		h.ops.done(first)
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("unrelated container delayed recovery")
		}
		h.ops.done(third)
		if !h.ops.try(node) {
			t.Fatal("reservation leaked")
		}
		h.ops.done(node)
	})
}
