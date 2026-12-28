package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

const workspaceRoute = "/api/storage/workspace"

type workspaceDocker struct {
	t                 *testing.T
	owner, id, digest string
	endpoint, daemon  string
	memory            int
	usagePaths        []string
	listener          net.Conn
	starts, stops     int
	ids               []string
	names, started    map[string]string
}

func (d *workspaceDocker) run(_ context.Context, args []string, _ int) (string, error) {
	if args[0] != "--host" || args[1] != d.endpoint {
		d.t.Fatal(args)
	}
	args = args[2:]
	switch args[0] {
	case "info":
		return d.daemon, nil
	case "ps":
		lines := []string{strings.Repeat("d", 64) + "\tproject-alpha-ops running internal"}
		for _, id := range d.ids {
			lines = append(lines, id+"\t"+d.names[id]+" running")
		}
		return strings.Join(lines, "\n"), nil
	case "container":
		if args[3] == sessionFormat {
			if d.id == "" {
				return "", fmt.Errorf("No such container: %s", platform.WorkspaceName)
			}
			return strings.Join([]string{d.id, "running", d.owner, d.digest}, " "), nil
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
		checkWorkspaceLimits(d.t, args, d.memory)
		cmd := strings.Join(args, " ")
		for _, flag := range []string{"--name " + platform.WorkspaceName, "--pull never", "--read-only", "--network none", "--cap-drop ALL", "--rm", "--cpus 0.25", "--entrypoint " + opsHelper, platform.WorkspaceImage() + " workspace-helper index"} {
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
		for _, path := range d.usagePaths {
			if !strings.Contains(cmd, "src="+path+",dst=/opt/alpha-usage/") {
				d.t.Fatal("missing physical mount", path, cmd)
			}
		}
		if strings.Contains(cmd, "docker.sock") || strings.Contains(cmd, "src=/,") || strings.Count(cmd, "readonly,bind-recursive=disabled") != len(d.ids)*2+len(d.usagePaths) {
			d.t.Fatal(cmd)
		}
		for _, arg := range args {
			if strings.HasSuffix(arg, ",dst="+indexSocket+",readonly") {
				path := strings.Split(strings.TrimPrefix(arg, "type=bind,src="), ",")[0]
				conn, err := net.Dial("unix", path)
				if err != nil {
					return "", err
				}
				d.listener = conn
			}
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
		d.listener.Close()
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
	d := &workspaceDocker{t: t, endpoint: "unix:///var/run/docker.sock", daemon: "dockerOne", memory: 128, ids: []string{a, b}, names: map[string]string{a: "train", b: "dev"}, started: map[string]string{a: "first", b: "first"}}
	p.api.workspaceNode.run = d.run
	return p, d
}

func (node *nodeWorkspace) docker(ctx context.Context, args ...string) (string, error) {
	endpoint, err := platform.ContainerEndpoint(node.db)
	if err != nil {
		return "", err
	}
	return (workspaceEngine{node: node, endpoint: endpoint}).docker(ctx, args...)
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
	targets := httpapi.JSONText(first["targets"])
	if !strings.Contains(targets, `"destination":"/workspace"`) || strings.Contains(targets, `"alias"`) || strings.Contains(targets, "/mnt/") || strings.Contains(targets, "/srv/") {
		t.Fatal("expected only container paths", targets)
	}
	p.Expect(201, "POST", "/api/users", object{"username": "second", "password": "Another-password-123", "role": "admin"}, nil)
	p.Login(false, "second", "Another-password-123")
	slices.Reverse(d.ids)
	reused := p.Expect(200, "POST", workspaceRoute, open, nil)
	if reused["session"] != id || reused["changed"] != false || d.starts != 1 {
		t.Fatal(reused)
	}
	if _, ok := reused["expires"]; ok {
		t.Fatal("the workspace must not expire")
	}
	p.Expect(405, "GET", workspaceRoute, nil, nil)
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
	p.Expect(400, "POST", workspaceRoute, object{"action": "close", "session": id}, nil)
	d.owner = "different-node"
	p.Expect(409, "POST", workspaceRoute, object{"action": "sync", "session": id}, nil)
	d.owner = "node-1"
	p.Expect(200, "POST", workspaceRoute, open, nil)
	p.Expect(201, "POST", "/api/users", object{"username": "reader", "password": "Reader-password-123", "role": "viewer"}, nil)
	p.Login(false, "reader", "Reader-password-123")
	p.Expect(403, "POST", workspaceRoute, open, nil)
	p.api.Close()
	if d.starts != 1 || d.stops != 1 {
		t.Fatal(d.starts, d.stops)
	}
}

func TestIdleWorkerStartsWithoutIndexing(t *testing.T) {
	p, d := workspacePlatform(t)
	ids := d.ids
	d.ids = nil
	_, session, err := p.api.manageWorkspace(t.Context(), "worker", workspaceRequest{Action: "start"})
	if err != nil {
		t.Fatal(err)
	}
	if session.Targets == nil || len(session.Targets) != 0 || d.starts != 1 {
		t.Fatal(session)
	}
	d.ids = ids
	p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	if d.starts != 2 || d.stops != 1 {
		t.Fatal("expected exactly one active container")
	}
	pool := &p.api.workspaceNode.indexes
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.sources) != 0 {
		t.Fatal("directory traversal before the first view")
	}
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
	status := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)
	if status["changed"] != true || status["session"] != first["session"] || d.stops != 0 {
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
		for i, arg := range args {
			if arg == platform.WorkspaceName {
				args[i] = platform.WorkspaceName + "-" + strings.Split(label, "=")[1]
			}
		}
		if args[2] == "ps" {
			args = append(args, "--filter", "label="+label)
		}
		return runDocker(ctx, args, timeout)
	}
	ids := []string{}
	var source, checkpoint string
	for _, name := range []string{"one", "two"} {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc", filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}
		if name == "one" {
			source = root
			checkpoint = filepath.Join(root, "docs", "checkpoint")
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
	hostDir := t.TempDir()
	swap := filepath.Join(hostDir, "swapfile")
	if err := os.WriteFile(swap, make([]byte, 256*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAttribution(t, p.api.db.Directory, fmt.Sprintf(`[
		{"path":%q,"host":"旧系统"},
		{"path":%q,"group":"交换区"},
		{"path":%q,"host":"已缺失"},
		{"container":%q,"owner":"alice"}
	]`, hostDir, swap, filepath.Join(hostDir, "missing"), ids[0]))
	ready := make(chan string, 2)
	p.api.Start(ctx, func(connected bool, err error) {
		if connected {
			ready <- node.current.Load().Session
		}
	})
	waitForHelper := func() string {
		t.Helper()
		select {
		case session := <-ready:
			return session
		case <-ctx.Done():
			t.Fatal("worker did not connect to its isolated helper")
			return ""
		}
	}
	first := waitForHelper()
	waitForWorkspaceUsage(t, &node.indexes, swap)
	w := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)
	id := w["session"].(string)
	if id != first {
		t.Fatal("opening storage replaced the running helper")
	}
	s := node.current.Load()
	if len(s.Targets) != 2 || strings.Contains(httpapi.JSONText(w), hostDir) {
		t.Fatal("private source in workspace response", s.Targets)
	}
	checkHostMounts(t, ctx, node, s, hostDir, swap)
	waitForWorkspaceUsage(t, &node.indexes, source)
	for _, size := range []int{0, 65536, 1} {
		if err := os.WriteFile(checkpoint, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		p.Expect(200, "POST", workspaceRoute, object{"action": "recheck", "session": id}, nil)
		waitForWorkspaceUsage(t, &node.indexes, source)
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
			if _, err := node.docker(ctx, "exec", id, "touch", src.alias+"/no-write"); err == nil {
				t.Fatal("writable ops mount")
			}
		}
	}
	checkInterruptedPass(t, ctx, p.api, id, source, waitForHelper)
}

func checkHostMounts(t *testing.T, ctx context.Context, node *nodeWorkspace, s *workspaceSession, hostDir, swap string) {
	t.Helper()
	node.indexes.mu.Lock()
	a := node.indexes.link.tally
	root := a.roots[hostDir]
	file := a.roots[swap]
	separate := root != nil && file != nil && root.bytes > 0 && root.bytes < file.bytes
	node.indexes.mu.Unlock()
	if !separate {
		t.Fatal("configured file repeated in parent or missing")
	}
	for _, r := range s.resources {
		if r.kind != resourceHostPath || r.alias == "" {
			continue
		}
		if !strings.HasPrefix(r.alias, "/opt/alpha-usage/") {
			t.Fatal("unexpected host alias", r.alias)
		}
		if _, err := node.docker(ctx, "exec", s.Session, "touch", r.alias); err == nil {
			t.Fatal("writable host mount")
		}
		if _, err := node.docker(ctx, "exec", s.Session, opsHelper, "workspace-helper", "list", r.alias, "", "0"); err == nil {
			t.Fatal("host mount listed")
		}
	}
}

func waitForWorkspaceUsage(t *testing.T, pool *workerIndexes, root string) {
	t.Helper()
	var want int64
	if err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if err == nil {
			var st syscall.Stat_t
			if err := syscall.Lstat(path, &st); err != nil {
				return err
			}
			want += st.Blocks * 512
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(10 * time.Second)
	for {
		pool.mu.Lock()
		if pool.link == nil {
			pool.mu.Unlock()
			t.Fatal("workspace listener disconnected")
		}
		a := pool.link.tally
		n := a.roots[root]
		if n == nil {
			pool.mu.Unlock()
			t.Fatal("missing physical source", root)
		}
		got, pending, gaps, changed := n.bytes, n.pending, n.gaps, a.changed
		finished := !a.cycle.finished.IsZero()
		pool.mu.Unlock()
		if finished && got == want && pending == 0 && gaps == 0 {
			return
		}
		select {
		case <-changed:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatalf("got %d bytes, %d pending, %d gaps, want %d", got, pending, gaps, want)
		}
	}
}

func TestWorkerRestoresListenerAfterFailedSync(t *testing.T) {
	p, d := workspacePlatform(t)
	first := p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	d.started[d.ids[0]] = "restarted"
	failOnce := true
	recovered := make(chan struct{})
	p.api.workspaceNode.run = func(ctx context.Context, args []string, timeout int) (string, error) {
		if args[2] != "run" {
			return d.run(ctx, args, timeout)
		}
		if failOnce {
			failOnce = false
			return "", fmt.Errorf("transient launch failure")
		}
		id, err := d.run(ctx, args, timeout)
		close(recovered)
		return id, err
	}
	p.api.Start(t.Context(), func(bool, error) {})
	p.Expect(409, "POST", workspaceRoute, object{"action": "sync", "session": first["session"]}, nil)
	select {
	case <-recovered:
	case <-time.After(5 * time.Second):
		t.Fatal("listener did not recover without a browser")
	}
	ready := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)
	if ready["session"] == first["session"] || d.starts != 2 || d.stops != 1 {
		t.Fatal(ready, d.starts, d.stops)
	}
}

func TestWorkspaceReadinessRejectsReplacedContainer(t *testing.T) {
	p, d := workspacePlatform(t)
	p.api.workspaceNode.run = func(ctx context.Context, args []string, timeout int) (string, error) {
		result, err := d.run(ctx, args, timeout)
		if args[2] == "container" && args[5] == sessionFormat && err == nil {
			return strings.Replace(result, d.id, strings.Repeat("f", 64), 1), nil
		}
		return result, err
	}
	_, _, err := p.api.manageWorkspace(t.Context(), "worker", workspaceRequest{Action: "start"})
	if err == nil || d.starts != 1 || d.stops != 1 || p.api.workspaceNode.current.Load() != nil {
		t.Fatal("accepted replaced helper", err, d.starts, d.stops)
	}
}

func TestMissingWorkspaceDocker(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Containers(t.Context(), "unix:///test.sock")
	if !errors.Is(err, exec.ErrNotFound) || !strings.Contains(err.Error(), "Docker CLI") || strings.Contains(err.Error(), "exec:") {
		t.Error("inventory", err)
	}
	p := newTestPlatform(t)
	_, _, openErr := p.api.manageWorkspace(t.Context(), "admin", workspaceRequest{Action: "open"})
	if openErr == nil || err == nil || openErr.Error() != err.Error() {
		t.Error("workspace", openErr)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Containers(ctx, "unix:///test.sock"); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "docker ps") {
		t.Error("canceled query", err)
	}
}

func TestWorkspaceDockerErrorsNameTheOperation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho offline >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, inventory := Containers(t.Context(), "unix:///test.sock")
	p := newTestPlatform(t)
	_, _, open := p.api.manageWorkspace(t.Context(), "admin", workspaceRequest{Action: "open"})
	for action, err := range map[string]error{"ps": inventory, "info": open} {
		if err == nil || !strings.Contains(err.Error(), "docker "+action) || !strings.Contains(err.Error(), "offline") {
			t.Fatalf("wrong Docker operation in %s error: %v", action, err)
		}
	}
}

func TestWorkspaceSocketSwitchRetiresSessionAndPages(t *testing.T) {
	p, old := workspacePlatform(t)
	node := &p.api.workspaceNode
	next := *old
	next.endpoint, next.daemon, next.starts = "unix:///custom.sock", "dockerTwo", 1
	node.run = func(ctx context.Context, args []string, seconds int) (string, error) {
		if args[1] == old.endpoint {
			return old.run(ctx, args, seconds)
		}
		return next.run(ctx, args, seconds)
	}
	ready := make(chan *workspaceSession, 4)
	p.api.Start(t.Context(), func(connected bool, err error) {
		if err != nil {
			t.Error(err)
		}
		if connected {
			ready <- node.current.Load()
		}
	})
	wait := func() *workspaceSession {
		t.Helper()
		select {
		case s := <-ready:
			return s
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not reconcile Docker configuration")
		}
		return nil
	}
	first := wait()
	target := first.Targets[0]
	key := target.key(target.Sources[0])
	idx := node.indexes.get(first.Session, key, true)
	refreshTestPage(idx, "", diskStat{Name: "old-file", Kind: "file", Bytes: 42})
	if err := p.api.db.Transaction(func(tx *sql.Tx) error {
		return platform.SetContainerSettings(tx, httpapi.JSONText(object{"endpoint": next.endpoint}))
	}); err != nil {
		t.Fatal(err)
	}
	q := object{"action": "list", "session": first.Session, "container": target.ID}
	p.Expect(409, "POST", workspaceRoute, q, nil)
	p.api.ContainerSettingsChanged()
	second := wait()
	if second.engine.endpoint != next.endpoint || second.engine.daemon != next.daemon || first.Session == second.Session || old.stops != 1 || next.stops != 0 {
		t.Fatal("wrong daemon binding or cleanup", old.stops, next.stops)
	}
	if node.indexes.get(second.Session, key, false) != nil {
		t.Fatal("restored a page from the previous daemon")
	}
	p.Expect(409, "POST", workspaceRoute, q, nil)
	q["session"] = second.Session
	out := p.Expect(200, "POST", workspaceRoute, q, nil)
	if strings.Contains(httpapi.JSONText(out), "old-file") {
		t.Fatal("cross-daemon cached entries")
	}
}

func TestWorkspaceDaemonReplacedAtSameEndpoint(t *testing.T) {
	p, old := workspacePlatform(t)
	first := p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	next := *old
	next.id, next.daemon, next.listener = "", "replacement", nil
	defer old.listener.Close()
	p.api.workspaceNode.run = next.run
	p.Expect(409, "POST", workspaceRoute, object{"action": "usage", "session": first["session"]}, nil)
	p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	if old.stops != 0 || next.stops != 0 || p.api.workspaceNode.current.Load().engine.daemon != next.daemon {
		t.Fatal("old container ID used on replacement daemon")
	}
}

func TestDockerEndpointIgnoresEnvironment(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://unwanted:2375")
	t.Setenv("DOCKER_CONTEXT", "unwanted")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
[ -z "$DOCKER_HOST$DOCKER_CONTEXT" ] && [ "$1 $2 $3" = "--host unix:///custom.sock ps" ] || exit 2
`), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Containers(t.Context(), "unix:///custom.sock"); err != nil {
		t.Fatal(err)
	}
}
