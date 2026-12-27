package storage

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExactHostRuleReusesContainerMount(t *testing.T) {
	root := t.TempDir()
	common := filepath.Join(root, "public")
	if err := os.Mkdir(common, 0o700); err != nil {
		t.Fatal(err)
	}
	disks := []Filesystem{{Mount: root, Used: 4096}}
	key, err := hostObject(common, root)
	if err != nil {
		t.Fatal(err)
	}
	targets := []workspaceTarget{
		{ID: "old", stopped: true, resources: []diskResource{{path: common, kind: resourceMount, destination: "/old"}}},
		{
			ID: "active", Sources: []workspaceSource{{"/workspace", "/mnt/active/workspace", common}},
			resources: []diskResource{{path: common, kind: resourceMount, destination: "/workspace"}},
		},
	}
	host := sourceGroup{"host", "公共工具"}
	plan := workspacePlan{targets: targets}
	plan.prepareMounts(disks, attributionRules{common: host, "old": {"group", "历史容器"}, "active": {"owner", "alice"}})
	if len(plan.mounts) != 1 || len(plan.resources) != 2 || len(plan.targets) != 1 || len(plan.targets[0].Sources) != 1 {
		t.Fatal("duplicate host source or changed browser access", plan)
	}
	for _, r := range plan.resources {
		if r.alias != "/mnt/active/workspace" || r.object != key || r.charge != host || r.id == "" {
			t.Fatal("mount missing verified attribution", r)
		}
	}
	a := newTally()
	a.start(plan.resources)
	req := a.next(time.Now())
	if len(req) != 1 || req[0].Expected == nil || *req[0].Expected != key || req[0].Details {
		t.Fatal("physical root missing identity guard", req)
	}
	a.complete([]tallySample{{Direct: 1024}})
	owners := map[string]string{}
	view := func(member string) *usageDisk {
		return a.overview(&workspaceSession{resources: plan.resources}, disks, owners, member).Disks[0]
	}
	d := view("")
	g := d.byName["host/Host"]
	if d.Difference != 3072 || len(d.Groups) != 1 || g == nil || len(g.Lines) != 1 || g.Lines[0].Name != host.name || g.Lines[0].Container != "" || g.Lines[0].Source != -1 {
		t.Fatal("wrong physical attribution", d)
	}
	hidden, _ := json.Marshal(view("other"))
	if strings.Contains(string(hidden), common) || strings.Contains(string(hidden), host.name) || strings.Contains(string(hidden), "active") {
		t.Fatal("private details visible", string(hidden))
	}
	owners["active"] = "alice"
	if g := view("").byName["shared/跨用户共享"]; g == nil || g.Allocated != 1024 {
		t.Fatal("mixed references were not shared")
	}
	owners["old"] = "alice"
	if g := view("").byName["owner/alice"]; g == nil || g.Allocated != 1024 {
		t.Fatal("explicit ownership lost")
	}
}

func TestOpenPreservesPhysicalOnlyPass(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			p, d := workspacePlatform(t)
			root := t.TempDir()
			d.memory = 768
			d.ids = nil
			d.usagePaths = []string{root}
			id := strings.Repeat("a", 64)
			setRule := func(name string) {
				row := object{"path": root, "host": name}
				if stopped {
					row = object{"container": id, "group": name}
				}
				raw, _ := json.Marshal([]object{row})
				writeAttribution(t, p.api.db.Directory, string(raw))
			}
			setRule("first")
			node := &p.api.workspaceNode
			if stopped {
				node.run = func(ctx context.Context, args []string, timeout int) (string, error) {
					if args[2] == "ps" {
						return id + " old exited", nil
					}
					if args[2] == "container" && args[5] == targetFormat {
						return fmt.Sprintf(`{"id":%q,"name":"/old","status":"exited","started":"earlier","driver":{"UpperDir":%q}}`, id, root), nil
					}
					return d.run(ctx, args, timeout)
				}
			}
			_, s, err := p.api.manageWorkspace(t.Context(), "worker", workspaceRequest{Action: "start"})
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Targets) != 0 || len(s.resources) != 1 {
				t.Fatal(s)
			}
			d.listener.SetDeadline(time.Now().Add(4 * time.Second))
			dec := gob.NewDecoder(d.listener)
			var batch []tallyPath
			if err := dec.Decode(&batch); err != nil || len(batch) != 1 {
				t.Fatal(batch, err)
			}
			if err := gob.NewEncoder(d.listener).Encode([]tallySample{{Direct: 512, Dirs: map[string]uint64{"next": 1}}}); err != nil {
				t.Fatal(err)
			}
			if err := dec.Decode(&batch); err != nil || len(batch) != 1 || batch[0].Path != "next" {
				t.Fatal(batch, err)
			}
			setRule("second")
			first := node.indexes.tally
			for range 2 {
				result := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)
				if result["session"] != s.Session || result["changed"] != true || d.starts != 1 || d.stops != 0 || node.indexes.tally != first {
					t.Fatal("opening the page replaced a live physical scan", result)
				}
				if r := node.current.Load().resources[0]; r.charge.name != "first" {
					t.Fatal("pending label applied before sync", r)
				}
			}
			res := p.Expect(201, "POST", workspaceRoute, object{"action": "sync", "session": s.Session}, nil)
			if res["session"] == s.Session || d.starts != 2 || d.stops != 1 || node.indexes.tally == first || node.current.Load().resources[0].charge.name != "second" {
				t.Fatal("sync did not replace the old scan", res)
			}
		})
	}
}

func TestHostRuleScopeAndUnverifiedMount(t *testing.T) {
	root := t.TempDir()
	public := filepath.Join(root, "public")
	link := filepath.Join(root, "link")
	if err := os.Mkdir(public, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(public, link); err != nil {
		t.Fatal(err)
	}
	disks := []Filesystem{{Mount: root, Used: 1024}}
	fallback := sourceGroup{"group", "原容器"}
	for _, rule := range []struct {
		kind         resourceKind
		path, charge string
	}{
		{resourceMount, public, "owner"},
		{resourceMount, public, "group"},
		{resourceMount, filepath.Join(public, "child"), "host"},
		{resourceWritableLayer, public, "host"},
		{resourceContainerLog, public, "host"},
	} {
		plan := workspacePlan{targets: []workspaceTarget{{ID: "id", resources: []diskResource{{kind: rule.kind, path: public}}}}}
		plan.prepareMounts(disks, attributionRules{"id": fallback, rule.path: {rule.charge, "不生效"}})
		if len(plan.resources) != 1 || plan.resources[0].charge != fallback || plan.resources[0].object != (fileKey{}) {
			t.Fatal("override escaped its exact mount scope", rule, plan)
		}
	}
	check := func(path, reason string) {
		t.Helper()
		plan := workspacePlan{targets: []workspaceTarget{{ID: "id", resources: []diskResource{{kind: resourceMount, path: path}, {kind: resourceMount, path: path}}}}}
		plan.prepareMounts(disks, attributionRules{"id": fallback, path: {"host", "公共工具"}})
		if len(plan.mounts) != 1 || len(plan.resources) != 3 || plan.resources[0].charge != fallback || plan.resources[1].charge != fallback {
			t.Fatal("unverified host rule displaced a Docker mount", plan)
		}
		a := newTally()
		a.start(plan.resources)
		a.update(a.roots[path], tallySample{Direct: 512})
		d := a.overview(&workspaceSession{resources: plan.resources}, disks, nil, "").Disks[0]
		if d.Gaps != 1 || d.GapReasons[reason] != 1 || d.Difference != 512 || d.byName["host/Host"] != nil || d.byName["group/原容器"] == nil {
			t.Fatal("wrong fallback credits or duplicate gap", d)
		}
	}
	check(link, "path")
	if os.Geteuid() != 0 {
		blocked := filepath.Join(public, "child")
		if err := os.Mkdir(blocked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(public, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(public, 0o700)
		check(blocked, "access")
	}
}

func TestStoppedHostMountDigestAndIdentity(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "toolkit")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	node := nodeWorkspace{run: func(_ context.Context, args []string, _ int) (string, error) {
		if args[2] == "ps" {
			return id + " old exited", nil
		}
		if args[2] != "container" || args[5] != targetFormat {
			t.Fatal(args)
		}
		return fmt.Sprintf(`{"id":%q,"name":"/old","status":"exited","started":"prior","mounts":[{"type":"bind","source":%q,"destination":"/tools"}]}`, id, root), nil
	}}
	plan := func(label string) workspacePlan {
		t.Helper()
		writeAttribution(t, dir, fmt.Sprintf(`[{"path":%q,"host":%q},{"container":%q,"group":"旧容器"}]`, root, label, id))
		p, err := (workspaceEngine{node: &node, endpoint: "unix:///test.sock", daemon: "test"}).plan(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := plan("工具")
	if len(first.targets) != 0 || len(first.mounts) != 1 || first.digest != plan("工具").digest || first.digest == plan("公共").digest {
		t.Fatal("incorrect matched mount plan or label digest", first)
	}
	a := newTally()
	a.start(first.resources)
	req := a.next(time.Now())
	if len(req) != 1 || req[0].Expected == nil || !strings.HasPrefix(req[0].Alias, "/opt/alpha-usage/") {
		t.Fatal("unverified or visible stopped mount", req)
	}
	if err := os.Rename(root, root+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if first.digest == plan("工具").digest {
		t.Fatal("replaced directory kept the old digest")
	}
	if os.Getenv("PROJECT_ALPHA_TEST_WORKSPACE") == "1" {
		read := isolatedProbe(t, first)
		sample := read(req[0])
		if sample.Issue != scanMount || sample.Direct != 0 || len(sample.Entries) != 0 {
			t.Fatal("replaced directory charged", sample)
		}
	}
}
