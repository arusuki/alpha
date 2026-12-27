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

func TestTetragonStopOnlyReservesItsService(t *testing.T) {
	for _, job := range []string{"create", "member", "restart", "link", "other-service"} {
		t.Run(job, func(t *testing.T) {
			s := newServiceFixture(t)
			h := s.handler
			s.service.Config.Labels["project-alpha.service"] = "tetragon"
			if job == "create" || job == "member" {
				if _, err := h.db.SQL.Exec("DELETE FROM container_records;DELETE FROM owners"); err != nil {
					t.Fatal(err)
				}
				s.docker.absent = true
			}
			run := h.services.serviceRun
			code, body := whileBlocked(t, func(block func()) (int, string) {
				h.services.serviceRun = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
					block()
					return run(ctx, endpoint, args, input)
				}
				return call(h, "POST", servicesPath+"/tetragon/stop", "{}", admin)
			}, func() {
				expectBusy(t, h, "POST", servicesPath+"/tetragon/restart", "{}")
				cfg := serviceConfigDefault("tetragon")
				expectBusy(t, h, "PUT", servicesPath+"/tetragon/settings", httpapi.JSONText(cfg))
				switch job {
				case "create":
					if code, body := call(h, "POST", httpapi.ContainersPath, `{"name":"training"}`, admin); code != 201 {
						t.Fatal(code, body)
					}
				case "member":
					if code, body := memberCall(h, "PUT", strings.Repeat("b", 32)); code != 200 {
						t.Fatal(code, body)
					}
				case "restart":
					if code, body := call(h, "POST", httpapi.ContainersPath+"/"+s.docker.c.ID+"/restart", "{}", admin); code != 200 {
						t.Fatal(code, body)
					}
				case "link":
					op := &operation{containers: []string{s.docker.c.ID}}
					if !h.ops.try(op) {
						t.Fatal("link endpoint was blocked")
					}
					h.ops.done(op)
				case "other-service":
					c := serviceConfigDefault(rootlessService)
					op, err := h.services.reserveService(rootlessService, c, c, "")
					if err != nil {
						t.Fatal(err)
					}
					h.ops.done(op)
				}
			})
			if code != 200 {
				t.Fatal(code, body)
			}
		})
	}
}

func TestMountMutationHoldsOnlyItsTarget(t *testing.T) {
	for _, action := range []string{"add", "remove"} {
		t.Run(action, func(t *testing.T) {
			s := newServiceFixture(t)
			h := s.handler
			bob, _ := addSecondContainer(t, h, s.docker)
			users := []string{"alice"}
			if action == "remove" {
				if code, body := s.configure(t, "alice"); code != 200 {
					t.Fatal(code, body)
				}
				users = nil
			}
			write := h.services.writeControl
			code, body := whileBlocked(t, func(block func()) (int, string) {
				h.services.writeControl = func(ctx context.Context, c ServiceConfig, args []string) (string, error) {
					if args[0] == action {
						block()
					}
					return write(ctx, c, args)
				}
				return s.configure(t, users...)
			}, func() {
				expectBusy(t, h, "POST", httpapi.ContainersPath+"/"+s.docker.c.ID+"/restart", "{}")
				expectBusy(t, h, "PUT", httpapi.OwnersPath, `{"container_id":"`+s.docker.c.ID+`","owner":"carol"}`)
				expectBusy(t, h, "POST", servicesPath+"/rootless-docker/stop", "{}")
				if code, body := call(h, "POST", httpapi.ContainersPath+"/"+bob.c.ID+"/stop", "{}", admin); code != 200 {
					t.Fatal(code, body)
				}
			})
			if code != 200 {
				t.Fatal(code, body)
			}
		})
	}
}

func TestMountServiceWaitAllowsLifecycleAndDefersReverseReconcile(t *testing.T) {
	s := newServiceFixture(t)
	h := s.handler
	if code, body := s.configure(t, "alice"); code != 200 {
		t.Fatal(code, body)
	}
	run := h.services.serviceRun
	code, body := whileBlocked(t, func(block func()) (int, string) {
		h.services.serviceRun = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
			if args[0] == "restart" {
				block()
			}
			return run(ctx, endpoint, args, input)
		}
		return call(h, "POST", servicesPath+"/rootless-docker/restart", "{}", admin)
	}, func() {
		if len(s.bindings) != 0 {
			t.Fatal("old mounts were not removed before restart")
		}
		path := httpapi.ContainersPath + "/" + s.docker.c.ID + "/restart"
		if code, body := call(h, "POST", path, "{}", admin); code != 200 || !strings.Contains(body, "warning") || !strings.Contains(body, errBusy.Error()) {
			t.Fatal("lost successful restart or failed to defer attachment", code, body)
		}
		overlap := serviceConfigDefault("dram-bw")
		overlap.SocketPath = "/var/run/docker.sock"
		overlap.Users = []string{"alice"}
		expectBusy(t, h, "PUT", servicesPath+"/dram-bw/settings", httpapi.JSONText(overlap))
		overlap.SocketPath = "/run/another.sock"
		overlap.ControlSocket = serviceConfigDefault(rootlessService).ControlSocket
		expectBusy(t, h, "PUT", servicesPath+"/dram-bw/settings", httpapi.JSONText(overlap))
		if len(s.bindings) != 0 {
			t.Fatal("reverse path modified mounts while service was restarting")
		}
	})
	if code != 200 || len(s.bindings) != 1 {
		t.Fatal(code, body, s.bindings)
	}
}

func TestMountServiceRechecksNewOwnersAfterLongCommand(t *testing.T) {
	s := newServiceFixture(t)
	h := s.handler
	run := h.services.serviceRun
	code, body := whileBlocked(t, func(block func()) (int, string) {
		h.services.serviceRun = func(ctx context.Context, endpoint string, args []string, input string) (string, error) {
			if args[0] == "update" {
				block()
			}
			return run(ctx, endpoint, args, input)
		}
		return s.configure(t, "alice")
	}, func() {
		if code, body := call(h, "PUT", httpapi.OwnersPath, `{"container_id":"`+s.docker.c.ID+`","owner":"carol"}`, admin); code != 200 {
			t.Fatal(code, body)
		}
	})
	if code != 200 || len(s.bindings) != 0 {
		t.Fatal("mount applied to a stale owner", code, body)
	}
}

func TestMountAdmissionChecksOldNewAndJournalTargets(t *testing.T) {
	s := newServiceFixture(t)
	h := s.handler
	bob, _ := addSecondContainer(t, h, s.docker)
	if code, body := s.configure(t, "alice"); code != 200 {
		t.Fatal(code, body)
	}
	cfg := serviceConfigDefault(rootlessService)
	cfg.Users = []string{"bob"}
	for _, id := range []string{s.docker.c.ID, bob.c.ID} {
		op := &operation{containers: []string{id}}
		if !h.ops.try(op) {
			t.Fatal("stale lock")
		}
		expectBusy(t, h, "PUT", servicesPath+"/rootless-docker/settings", httpapi.JSONText(cfg))
		h.ops.done(op)
	}
	saved, err := serviceConfig(h.db, rootlessService)
	if err != nil || len(saved.Users) != 1 || saved.Users[0] != "alice" || len(s.bindings) != 1 {
		t.Fatal(saved, err, s.bindings)
	}
	// Journal entries survive interrupted revocations and can differ from Users.
	if err := cfg.save(h.db, rootlessService, "test"); err != nil {
		t.Fatal(err)
	}
	op := &operation{containers: []string{s.docker.c.ID}}
	if !h.ops.try(op) {
		t.Fatal("target busy")
	}
	expectBusy(t, h, "POST", servicesPath+"/rootless-docker/apply", "{}")
	h.ops.done(op)
	if _, err := h.services.reserveService(rootlessService, saved, saved, ""); err == nil {
		t.Fatal("accepted stale settings")
	}
}

func TestMountSettingsRespectStoppedServiceDestinations(t *testing.T) {
	s := newServiceFixture(t)
	root := serviceConfigDefault(rootlessService)
	root.Users = []string{"alice"}
	if err := root.save(s.handler.db, rootlessService, "admin"); err != nil {
		t.Fatal(err)
	}
	next := serviceConfigDefault("dram-bw")
	next.SocketPath = root.SocketPath
	next.Users = []string{"alice"}
	code, body := call(s.handler, "PUT", servicesPath+"/dram-bw/settings", httpapi.JSONText(next), admin)
	if code != 409 || !strings.Contains(body, "目标路径已被其他服务使用") {
		t.Fatal(code, body)
	}
	saved, err := serviceConfig(s.handler.db, "dram-bw")
	if err != nil || len(saved.Users) != 0 || len(s.calls) != 0 {
		t.Fatal("conflicting configuration was applied", err)
	}
}
