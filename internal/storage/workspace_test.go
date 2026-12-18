package storage

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

const workspaceRoute = "/api/storage/workspace"

type workspaceDocker struct {
	t                 *testing.T
	owner, id, digest string
	starts, stops     int
	ids               []string
	names, started    map[string]string
}

func (d *workspaceDocker) run(_ context.Context, args []string, _ int) (string, error) {
	if args[0] != "--host" || args[1] != opsEndpoint {
		d.t.Fatal(args)
	}
	args = args[2:]
	switch args[0] {
	case "ps":
		lines := []string{strings.Repeat("d", 64) + "\tproject-alpha-ops internal"}
		for _, id := range d.ids {
			lines = append(lines, id+"\t"+d.names[id])
		}
		return strings.Join(lines, "\n"), nil
	case "container":
		if args[3] == sessionFormat {
			if d.id == "" {
				return "", fmt.Errorf("No such container: %s", opsName)
			}
			return strings.Join([]string{d.id, "running", time.Now().UTC().Format(time.RFC3339Nano), d.owner, d.digest}, " "), nil
		}
		var out strings.Builder
		for _, id := range args[4:] {
			if !slices.Contains(d.ids, id) {
				return "", fmt.Errorf("No such container: %s", id)
			}
			name := d.names[id]
			fmt.Fprintln(&out, httpapi.JSONText(object{"id": id, "name": "/" + name, "status": "running", "started": d.started[id], "driver": object{"MergedDir": "/docker/" + name + "/merged"}, "mounts": []any{
				object{"Type": "bind", "Source": "/srv/" + name, "Destination": "/workspace"},
				object{"Type": "bind", "Source": "/", "Destination": "/data"},
				object{"Type": "bind", "Source": "/var/run/docker.sock", "Destination": "/home"},
			}}))
		}
		return out.String(), nil
	case "run":
		if d.id != "" {
			d.t.Fatal("second ops container created")
		}
		cmd := strings.Join(args, " ")
		for _, flag := range []string{"--name " + opsName, "--read-only", "--network none", "--cap-drop ALL", "--rm", "--cpus 0.25", "bind-recursive=disabled"} {
			if !strings.Contains(cmd, flag) {
				d.t.Fatalf("missing %s: %s", flag, cmd)
			}
		}
		for _, id := range d.ids {
			name := d.names[id]
			for _, mount := range []string{"src=/docker/" + name + "/merged,dst=/mnt/" + name + "/rootfs,readonly", "src=/srv/" + name + ",dst=/mnt/" + name + "/workspace,readonly"} {
				if !strings.Contains(cmd, mount) {
					d.t.Fatal("missing", mount, cmd)
				}
			}
		}
		if strings.Contains(cmd, "docker.sock") || strings.Contains(cmd, "src=/,") {
			d.t.Fatal(cmd)
		}
		for _, arg := range args {
			if value, ok := strings.CutPrefix(arg, planLabel+"="); ok {
				d.digest = value
			}
			if value, ok := strings.CutPrefix(arg, opsLabel+"="); ok {
				d.owner = value
			}
		}
		d.starts++
		d.id = strings.Repeat(strconv.Itoa(d.starts), 64)
		return d.id, nil
	case "exec":
		if args[1] != d.id {
			return "", fmt.Errorf("stale instance")
		}
		alias := args[5]
		return httpapi.JSONText(object{"entries": []object{{"name": alias, "kind": "file"}}}), nil
	case "rm":
		if args[2] != d.id {
			d.t.Fatal("removed unrelated container", args)
		}
		d.stops++
		d.id = ""
		return "", nil
	}
	d.t.Fatal(args)
	return "", nil
}

func workspacePlatform(t *testing.T) (*testPlatform, *workspaceDocker) {
	t.Helper()
	p := newTestPlatform(t)
	p.Login(true, "administrator", "A-test-password-123")

	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	d := &workspaceDocker{t: t, ids: []string{a, b}, names: map[string]string{a: "train", b: "dev"}, started: map[string]string{a: "first", b: "first"}}
	p.api.workspaceNode.run = d.run
	return p, d
}

func TestWorkspaceNodeSharedAcrossAdmins(t *testing.T) {
	p, d := workspacePlatform(t)
	p.Expect(400, "POST", workspaceRoute, object{"action": "open", "container": d.ids[0]}, nil)
	open := object{"action": "open"}
	first := p.Expect(201, "POST", workspaceRoute, open, nil)
	id := first["session"]
	if len(first["targets"].([]any)) != 2 {
		t.Fatal(first)
	}
	p.Expect(201, "POST", "/api/users", object{"username": "second", "password": "Another-password-123", "role": "admin"}, nil)
	p.Login(false, "second", "Another-password-123")
	slices.Reverse(d.ids)
	reused := p.Expect(200, "POST", workspaceRoute, open, nil)
	if reused["session"] != id || reused["changed"] != false || d.starts != 1 {
		t.Fatal(reused)
	}
	// A restarted worker must recover the same instance, not start another.
	p.api.workspaceNode.current.Store(nil)
	p.Expect(200, "GET", workspaceRoute, nil, nil)
	q := object{"action": "list", "session": id, "source": 1, "path": "docs"}
	p.Expect(400, "POST", workspaceRoute, q, nil)
	for _, cid := range d.ids {
		q["container"] = cid
		data := p.Expect(200, "POST", workspaceRoute, q, nil)
		if !strings.Contains(httpapi.JSONText(data), "/mnt/"+d.names[cid]+"/workspace") {
			t.Fatal(data)
		}
	}
	for _, path := range []string{"/", "a/../../etc", "..", "/etc", "a//b", "a/./b", "bad\x00path"} {
		q["path"] = path
		p.Expect(400, "POST", workspaceRoute, q, nil)
	}
	p.Expect(409, "POST", workspaceRoute, object{"action": "close", "session": d.ids[0]}, nil)
	d.owner = "different-node"
	p.Expect(409, "POST", workspaceRoute, object{"action": "close", "session": id}, nil)
	d.owner = "node-1"
	p.Expect(200, "POST", workspaceRoute, object{"action": "close", "session": id}, nil)
	p.Expect(409, "POST", workspaceRoute, q, nil)
	p.Expect(201, "POST", "/api/users", object{"username": "reader", "password": "Reader-password-123", "role": "viewer"}, nil)
	p.Login(false, "reader", "Reader-password-123")
	p.Expect(403, "GET", workspaceRoute, nil, nil)
	p.Expect(403, "POST", workspaceRoute, open, nil)
	if d.starts != 1 || d.stops != 1 {
		t.Fatal(d.starts, d.stops)
	}
}

func TestWorkspaceUsagePollDoesNotReadDirectory(t *testing.T) {
	p, d := workspacePlatform(t)
	plan := p.Expect(200, "GET", workspaceRoute, nil, nil)
	if plan["total"] != float64(2) || plan["available"] != float64(2) || plan["containers"] != nil {
		t.Fatal(plan)
	}
	session := p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)["session"].(string)
	q := object{"action": "list", "usage_only": true, "session": session, "container": d.ids[0], "source": 1, "path": "docs"}
	node := &p.api.workspaceNode
	node.run = func(context.Context, []string, int) (string, error) {
		t.Fatal("cache poll invoked Docker")
		return "", nil
	}
	key := measurementKey{session, "/mnt/train/workspace", "docs"}
	node.measurements.running = &key
	pending := p.Expect(200, "POST", workspaceRoute, q, nil)
	if pending["measuring"] != true || pending["entries"] != nil {
		t.Fatal(pending)
	}
	node.measurements.running = nil
	node.measurements.recent = []workspaceMeasurement{{key: key, data: object{"allocated": 4096}}}
	done := p.Expect(200, "POST", workspaceRoute, q, nil)
	if done["measurement"].(object)["allocated"] != float64(4096) || done["entries"] != nil {
		t.Fatal(done)
	}
	q["refresh_usage"] = true
	p.Expect(400, "POST", workspaceRoute, q, nil)
	q["action"] = "measure"
	p.Expect(400, "POST", workspaceRoute, q, nil)
	delete(q, "refresh_usage")
	q["action"] = "list"
	q["session"] = "expired"
	p.Expect(409, "POST", workspaceRoute, q, nil)
}

func TestWorkspaceConcurrentOpen(t *testing.T) {
	p, d := workspacePlatform(t)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			status, _, err := p.api.manageWorkspace(t.Context(), "admin", workspaceRequest{Action: "open"})
			if err != nil || (status != http.StatusCreated && status != http.StatusOK) {
				t.Errorf("open: %d %v", status, err)
			}
		})
	}
	wg.Wait()
	if d.starts != 1 || d.stops != 0 {
		t.Fatal(d.starts, d.stops)
	}
}

func TestWorkspaceReconcileMembership(t *testing.T) {
	p, d := workspacePlatform(t)
	first := p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	sync := object{"action": "sync", "session": first["session"]}
	p.Expect(200, "POST", workspaceRoute, sync, nil)
	if d.starts != 1 || d.stops != 0 {
		t.Fatal("unchanged plan recreated workspace")
	}
	a, b := d.ids[0], d.ids[1]
	q := object{"action": "list", "session": first["session"], "container": a, "path": "docs"}
	d.started[a] = "restarted"
	p.Expect(409, "POST", workspaceRoute, q, nil)
	status := p.Expect(200, "GET", workspaceRoute, nil, nil)
	if !strings.Contains(httpapi.JSONText(status), `"changed":true`) || d.stops != 0 {
		t.Fatal(status)
	}
	// The other mounted target remains usable while an admin decides when to rebuild.
	q["container"] = b
	p.Expect(200, "POST", workspaceRoute, q, nil)
	q["container"] = a
	p.Expect(409, "POST", workspaceRoute, q, nil)
	next := p.Expect(201, "POST", workspaceRoute, sync, nil)
	p.Expect(409, "POST", workspaceRoute, sync, nil)
	p.Expect(409, "POST", workspaceRoute, q, nil)
	sync["session"] = next["session"]
	d.names[b] = "renamed"
	c := strings.Repeat("c", 64)
	d.ids = []string{b, c}
	d.names[c], d.started[c] = "train", "new"
	last := p.Expect(201, "POST", workspaceRoute, sync, nil)
	q["session"] = last["session"]
	p.Expect(400, "POST", workspaceRoute, q, nil)
	q["container"] = c
	p.Expect(200, "POST", workspaceRoute, q, nil)
	if d.starts != 3 || d.stops != 2 {
		t.Fatal(d.starts, d.stops)
	}
}

func TestWorkspaceMeasurementsFollowAliasAndSession(t *testing.T) {
	node := &nodeWorkspace{}
	done := make(chan struct{})
	node.run = func(_ context.Context, args []string, _ int) (string, error) {
		<-done
		return httpapi.JSONText(object{"alias": args[7]}), nil
	}
	key := measurementKey{"session", "/mnt/one/workspace", "docs"}
	other := measurementKey{"session", "/mnt/two/workspace", "docs"}
	node.measurements.attach(node, key, true, object{})
	busy := object{}
	node.measurements.attach(node, other, true, busy)
	if busy["busy"] != true || busy["measurement"] != nil {
		t.Fatal(busy)
	}
	close(done)
	for _, item := range []measurementKey{key, other} {
		node.measurements.attach(node, item, true, object{})
		for deadline := time.Now().Add(time.Second); ; {
			result := object{}
			node.measurements.attach(node, item, false, result)
			if result["measurement"] != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("measurement missing", result)
			}
			time.Sleep(time.Millisecond)
		}
	}
	for _, item := range []measurementKey{key, other} {
		result := object{}
		node.measurements.attach(node, item, false, result)
		if !strings.Contains(httpapi.JSONText(result), item.alias) {
			t.Fatal(result)
		}
	}
	key.session = "new"
	result := object{}
	node.measurements.attach(node, key, false, result)
	if result["measurement"] != nil {
		t.Fatal("stale results reused")
	}
}

func TestDockerWorkspaceIntegration(t *testing.T) {
	if os.Getenv("PROJECT_ALPHA_TEST_WORKSPACE") != "1" {
		t.Skip("opt in to local Docker workspace integration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	p, _ := workspacePlatform(t)
	node := &p.api.workspaceNode
	// Scope discovery to this test's disposable containers on shared hosts.
	label := "alpha.workspace-test=" + platform.RandomHex(10)
	node.run = func(ctx context.Context, args []string, timeout int) (string, error) {
		if args[2] == "ps" {
			args = append(args, "--filter", "label="+label)
		}
		return runDocker(ctx, args, timeout)
	}
	ids := []string{}
	for _, name := range []string{"one", "two"} {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc", filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}
		raw, err := node.docker(ctx, "run", "--detach", "--rm", "--pull", "never", "--network", "none", "--label", label, "--mount", "type=bind,src="+root+",dst=/workspace", "alpine:latest", "sleep", "90")
		if err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSpace(raw)
		t.Cleanup(func() { _, _ = node.docker(context.Background(), "rm", "-f", id) })
		if _, err := node.docker(ctx, "exec", id, "touch", "/workspace/docs/"+name, "/tmp/root-"+name); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	w := p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	id := w["session"].(string)
	t.Cleanup(func() { _, _ = node.docker(context.Background(), "rm", "-f", id) })
	s := node.current.Load()
	if len(s.Targets) != 2 {
		t.Fatal(s.Targets)
	}
	for i, name := range []string{"one", "two"} {
		q := object{"action": "list", "session": id, "container": ids[i], "source": 1, "path": "docs"}
		if !strings.Contains(httpapi.JSONText(p.Expect(200, "POST", workspaceRoute, q, nil)), name) {
			t.Fatal("wrong alias", name)
		}
		q["path"] = "escape"
		p.Expect(409, "POST", workspaceRoute, q, nil)
		q["source"], q["path"] = 0, "tmp"
		if !strings.Contains(httpapi.JSONText(p.Expect(200, "POST", workspaceRoute, q, nil)), "root-"+name) {
			t.Fatal("wrong merged root", name)
		}
	}
	for _, target := range s.Targets {
		for _, src := range target.Sources {
			if _, err := node.docker(ctx, "exec", id, "touch", src.Alias+"/no-write"); err == nil {
				t.Fatal("writable ops mount")
			}
		}
	}
}
