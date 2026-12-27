package storage

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeAttribution(t *testing.T, dir, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, attributionConfig), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAttributionRequiresExactSourcesAndLabels(t *testing.T) {
	dir := t.TempDir()
	if rules, err := readAttribution(dir); err != nil || rules != nil {
		t.Fatal(rules, err)
	}
	for _, row := range []string{
		"null", "{}", "[] []", "[null]", "[]\xff", `[{"owner":"bob"}]`,
		`[{"path":"/var"}]`, `[{"path":"/","host":"system"}]`, `[{"path":"dir","host":"system"}]`,
		`[{"path":"/var/../srv","owner":"x"}]`, `[{"path":"/dev/sda","owner":"bob"}]`,
		`[{"path":"/etc/ssh","host":"x"}]`, `[{"path":"/srv","owner":"bob","owner":"alice"}]`,
		`[{"path":"/data","Owner":"alice"}]`, `[{"path":"/data","owner":"alice","group":"bob"}]`,
		`[{"path":"/data","group":"bad/label"}]`, `[{"path":"/data","group":null}]`,
		`[{"path":"/data","group":"a"},{"path":"/data","owner":"b"}]`, `[{"container":"abcdef12","owner":"alice"}]`,
		`[{"path":"/data","host":"one\ntwo"}]`, `[{"path":"/data","group":"  "}]`,
		`[{"path":"/data","path":"/var","owner":"bob"}]`, `[{"path":"/data","owner":"bob","unknown":true}]`,
	} {
		writeAttribution(t, dir, row)
		if _, err := readAttribution(dir); err == nil || !strings.Contains(err.Error(), attributionConfig) {
			t.Fatalf("invalid attribution accepted: %s (%v)", row, err)
		}
	}
	id := strings.Repeat("c", 64)
	writeAttribution(t, dir, fmt.Sprintf(`[{"owner":"alice","path":"/data/old"},{"container":%q,"group":"历史实验"},{"path":"/data","host":"旧系统"}]`, id))
	rules, err := readAttribution(dir)
	if err != nil || len(rules) != 3 || rules["/data/old"] != (sourceGroup{"owner", "alice"}) || rules[id] != (sourceGroup{"group", "历史实验"}) || rules["/data"] != (sourceGroup{"host", "旧系统"}) {
		t.Fatal(rules, err)
	}
}

func TestHostRootsArePhysicalOnly(t *testing.T) {
	dir := t.TempDir()
	legacy, mounted := filepath.Join(dir, "old"), filepath.Join(dir, "docker")
	for _, path := range []string{legacy, mounted} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	swap, missing, link := filepath.Join(dir, "swapfile"), filepath.Join(dir, "gone"), filepath.Join(dir, "alias")
	if err := os.Symlink(legacy, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swap, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	rules := attributionRules{
		dir: {"host", "旧系统"}, swap: {"host", "旧系统交换文件"}, legacy: {"owner", "alice"},
		missing: {"host", "缺失来源"}, link: {"group", "禁止别名"}, mounted: {"owner", "ignored"},
		filepath.Join(mounted, "sub"): {"owner", "ignored too"}, "one": {"group", "ignored ID"},
	}
	disks := []Filesystem{{Mount: dir, Used: 10000}}
	plan := workspacePlan{targets: []workspaceTarget{
		{
			ID: "one", Sources: []workspaceSource{{"/workspace", "/mnt/one", mounted}},
			resources: []diskResource{{kind: resourceMount, path: mounted, destination: "/workspace"}},
		},
		{ID: "stopped", stopped: true, resources: []diskResource{{kind: resourceMount, path: missing}}},
	}}
	plan.prepareMounts(disks, rules)
	if len(plan.targets) != 1 || len(plan.targets[0].Sources) != 1 || len(plan.mounts) != 4 {
		t.Fatal("unexpected browser target or duplicate physical mount", plan)
	}
	for _, m := range plan.mounts {
		if strings.Contains(m, link) || strings.Contains(m, missing) || !strings.HasSuffix(m, ",readonly,bind-recursive=disabled") {
			t.Fatal(m)
		}
	}
	a := newTally()
	a.start(plan.resources)
	if len(a.roots) != 4 || a.roots[swap].lane.object == nil || a.roots[legacy].lane.object == nil {
		t.Fatal("configured directory or file missing", a.roots)
	}
	paths := a.next(time.Now())
	samples := make([]tallySample, len(paths))
	for i, request := range paths {
		path := a.byAlias[request.Alias]
		if request.Details || (request.Expected == nil) != (path == mounted) {
			t.Fatal("unexpected detail or identity probe", request)
		}
		if path == dir {
			for _, name := range []string{"docker", "old", "swapfile", "alias", "gone"} {
				if !slices.Contains(request.Skip, name) {
					t.Fatal("nested source counted with parent", name, request)
				}
			}
		}
		samples[i] = tallySample{Direct: 512}
		if path == mounted || path == legacy {
			samples[i].Links = map[fileKey]int64{{1, 2}: 1024}
		}
	}
	if !a.complete(samples) {
		t.Fatal("scan rejected")
	}
	session := &workspaceSession{resources: plan.resources}
	owners := map[string]string{"one": "alice"}
	view := func(member string) *usageDisk {
		return a.overview(session, disks, owners, member).Disks[0]
	}
	d := view("")
	if d.Difference != 6928 || d.Missing != 1 || d.Gaps != 2 || len(d.Unavailable) != 2 || len(d.Groups) != 2 {
		t.Fatal(d)
	}
	if g := d.byName["host/Host"]; g == nil || g.Allocated != 1024 || len(g.Lines) != 2 {
		t.Fatal("wrong host breakdown", g)
	}
	if g := d.byName["owner/alice"]; g == nil || g.Allocated != 2048 || len(g.Lines) != 2 {
		t.Fatal("configured fallback displaced an owner", g)
	}
	member := view("one")
	raw, _ := json.Marshal(member)
	for _, secret := range []string{legacy, mounted, swap, link, missing, "禁止别名", "缺失来源", "旧系统交换文件", "ignored", "宿主路径"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("private attribution visible", secret, string(raw))
		}
	}
	if member.byName["owner/alice"].Allocated != 2048 || len(member.byName["owner/alice"].Lines) != 2 || !strings.Contains(string(raw), "其他计量来源") {
		t.Fatal("masked subtotal missing", string(raw))
	}
	delete(owners, "one")
	d = view("")
	if d.byName["group/ignored ID"].Allocated != 512 || d.byName["owner/alice"].Allocated != 512 || d.byName["shared/跨用户共享"].Allocated != 1024 || d.Difference != 6928 {
		t.Fatal("changed owner did not invalidate hard-link allocation", d)
	}
	if err := WorkspaceHelper(t.Context(), []string{"list", a.roots[legacy].name, "", "0"}, io.Discard); err == nil {
		t.Fatal("accounting root was browsable")
	}
}

func TestAttributionStartsWithoutBrowserAndNeverGrantsAccess(t *testing.T) {
	p, d := workspacePlatform(t)
	d.memory = 768
	cfg := func(label string) {
		writeAttribution(t, p.api.db.Directory, fmt.Sprintf(`[{"container":%q,"owner":%q}]`, d.ids[0], label))
	}
	cfg("alice")
	_, session, err := p.api.manageWorkspace(t.Context(), "worker", workspaceRequest{Action: "start"})
	if err != nil {
		t.Fatal(err)
	}
	pool := &p.api.workspaceNode.indexes
	pool.mu.Lock()
	active := pool.link.tally.active
	pool.mu.Unlock()
	if !active || len(session.Targets) != 2 {
		t.Fatal("worker waited for a browser")
	}
	id, err := p.api.db.OwnedContainer(t.Context(), "alice")
	if err != nil || id != "" {
		t.Fatal("accounting rule granted ownership", id, err)
	}
	first := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)
	if !strings.Contains(fmt.Sprint(first["targets"]), "accounting:alice") || first["changed"] != false {
		t.Fatal(first)
	}
	cfg("bob")
	changed := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)
	if changed["changed"] != true || d.starts != 1 || strings.Contains(fmt.Sprint(changed["targets"]), "accounting:bob") {
		t.Fatal("active plan was silently replaced", changed)
	}
	writeAttribution(t, p.api.db.Directory, "{}")
	p.Expect(503, "POST", workspaceRoute, object{"action": "sync", "session": session.Session}, nil)
	if d.starts != 1 || d.stops != 0 {
		t.Fatal("malformed rules interrupted the current workspace")
	}
	cfg("bob")
	next := p.Expect(201, "POST", workspaceRoute, object{"action": "sync", "session": session.Session}, nil)
	if !strings.Contains(fmt.Sprint(next["targets"]), "accounting:bob") || d.starts != 2 {
		t.Fatal("new rules did not apply after sync", next)
	}
}

func TestHostAndMemberWithSameNameAreDifferentOwners(t *testing.T) {
	refs := []diskResource{
		{id: "a", kind: resourceMount, path: "/a", alias: "/mnt/a", mount: "/"},
		{kind: resourceImageLayer, path: "/a", alias: "/mnt/a", mount: "/"},
	}
	a := newTally()
	a.start(refs)
	a.update(a.roots["/a"], tallySample{Direct: 512})
	view := a.overview(&workspaceSession{resources: refs}, []Filesystem{{Mount: "/"}}, map[string]string{"a": "Host"}, "")
	if g := view.Disks[0].byName["shared/跨用户共享"]; g == nil || g.Allocated != 512 {
		t.Fatal("owner name shadowed system identity", view)
	}
}
