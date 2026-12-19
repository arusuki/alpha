package storage

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestPhysicalAttributionAndPrivacy(t *testing.T) {
	resources := []diskResource{
		{path: "/models", alias: "/mnt/one", kind: "挂载", mount: "/", id: "container-a"},
		{path: "/models", alias: "/mnt/two", kind: "挂载", mount: "/", id: "container-b"},
		{path: "/models/team", alias: "/mnt/team", kind: "挂载", mount: "/", id: "container-c"},
		{path: "/image", alias: "/mnt/layer", kind: "镜像层", mount: "/"},
		{path: "/data/user", alias: "/mnt/user", kind: "挂载", destination: "/private", mount: "/data", id: "container-c"},
		{path: "/data/other", alias: "/mnt/other", kind: "可写层", mount: "/data", id: "123456789abc"},
	}
	a := newTally()
	a.start(resources)
	if len(a.roots) != 5 {
		t.Fatal("same directory counted twice")
	}
	for path, n := range a.roots {
		s := tallySample{Watch: 1, Direct: 100}
		if path == "/models" {
			s.Dirs = map[string]uint64{"team": 4}
		}
		a.update(n, s)
	}
	if a.roots["/models"].pending != 0 {
		t.Fatal("nested source scheduled twice")
	}
	owners := map[string]string{"container-a": "alice", "container-b": "alice", "container-c": "bob"}
	disks := []Filesystem{{Mount: "/", Used: 500}, {Mount: "/data", Used: 250}}
	s := &workspaceSession{resources: resources}
	o := a.overview(s, disks, owners, "")
	d := o.Disks[0]
	if len(d.Groups) != 3 || d.Difference != 200 || o.Disks[1].Difference != 50 || d.Pending != 0 {
		t.Fatal(o)
	}
	for _, key := range []string{"owner/alice", "host/Host", "shared/跨用户共享"} {
		if g := d.byName[key]; g == nil || g.Allocated != 100 {
			t.Fatal("wrong share", key, d.Groups)
		}
	}
	personal := a.overview(s, disks, owners, "container-a")
	for i, disk := range personal.Disks {
		admin := o.Disks[i]
		if disk.Difference != admin.Difference || len(disk.Groups) != len(admin.Groups) {
			t.Fatal("member totals diverged", disk)
		}
		for key, want := range admin.byName {
			got := disk.byName[key]
			if got == nil || got.Allocated != want.Allocated || got.Pending != want.Pending || got.Gaps != want.Gaps {
				t.Fatal("member attribution diverged", key, got, want)
			}
			if (len(got.Lines) > 0) != (key == "owner/alice") {
				t.Fatal("unexpected detail visibility", key, got.Lines)
			}
		}
	}
	for _, key := range []string{"owner/bob", "owner/未归属 · 12345678"} {
		if g := personal.Disks[1].byName[key]; g == nil || g.Allocated != 100 {
			t.Fatal("missing individual total", key, g)
		}
	}
	raw, _ := json.Marshal(personal)
	for _, private := range []string{"123456789abc", "container-c", "container-b", "/private", "/models", "/image"} {
		if strings.Contains(string(raw), private) {
			t.Fatal("leaked private attribution", private, string(raw))
		}
	}
}

func TestTallyEventsAndHardLinkOwnership(t *testing.T) {
	r := []diskResource{
		{path: "/a", alias: "/mnt/a", kind: "可写层", mount: "/", id: "a"},
		{path: "/b", alias: "/mnt/b", kind: "日志及容器数据", mount: "/", id: "b"},
	}
	a := newTally()
	a.start(r)
	if count := len(a.next().Paths); count != 2 {
		t.Fatal(count)
	}
	links := map[fileKey]int64{{3, 10}: 4096}
	a.complete([]tallySample{{Watch: 1, Direct: 512, Links: links}, {Watch: 2, Direct: 512, Links: links}})
	view := func() *usageDisk {
		return a.overview(&workspaceSession{resources: r}, []Filesystem{{Mount: "/", Used: 10000}}, map[string]string{"a": "alice", "b": "bob"}, "").Disks[0]
	}
	disk := view()
	if disk.Difference != 4880 || disk.byName["shared/跨用户共享"].Allocated != 4096 {
		t.Fatal(disk)
	}
	a.invalidate([]int{1, 1, 1})
	if next := a.next(); len(next.Paths) != 1 || next.Paths[0].Alias != "/mnt/a" {
		t.Fatal("event coalescing", next)
	}
	a.complete([]tallySample{{Watch: 1, Direct: 512}})
	disk = view()
	if disk.Difference != 4880 || disk.byName["owner/bob"].Allocated != 4608 {
		t.Fatal("link not transferred", disk)
	}
	a.invalidate([]int{1})
	a.next()
	a.complete([]tallySample{{Watch: 1, Direct: 512, Dirs: map[string]uint64{"deep": 7}}})
	if view().Pending != 1 {
		t.Fatal("unmeasured directory was shown as complete")
	}
	a.next()
	a.complete([]tallySample{{Watch: -1, Direct: 64}})
	if view().Gaps != 1 {
		t.Fatal("missing coverage not reported")
	}
	a.invalidate([]int{1})
	a.next()
	a.complete([]tallySample{{Watch: 1, Direct: 512}})
	if disk = view(); disk.Gaps != 0 || disk.Difference != 4880 {
		t.Fatal("removal", disk)
	}
}

func TestMountPlanExcludesFilesystemRootAndMergedLayer(t *testing.T) {
	target := inspectedTarget{ID: "alpha", Name: "hidden", Status: "running", Driver: map[string]string{"MergedDir": "/docker/merged", "UpperDir": "/docker/diff", "LowerDir": "/layers/base/diff"}, LogPath: "/logs/id/output.log"}
	target.Mounts = append(target.Mounts, struct{ Type, Source, Destination string }{"bind", "/data", "/data"})
	plan := workspacePlan{targets: []workspaceTarget{target.target()}}
	plan.prepareMounts([]Filesystem{{Mount: "/"}, {Mount: "/data"}})
	if len(plan.resources) != 3 {
		t.Fatal(plan.resources)
	}
	for _, r := range plan.resources {
		if r.path == "/data" || r.path == "/docker/merged" {
			t.Fatal(r)
		}
	}
}

func TestTallyRefreshesOnlyAffectedBranches(t *testing.T) {
	a := newTally()
	const alias = "/mnt/alice"
	key := mountKey{source: "/alice"}
	a.start([]diskResource{{path: key.source, alias: alias, id: "a"}})
	link := &indexLink{tally: a, keys: map[string]mountKey{alias: key}}
	idx := newMountIndex()
	idx.alias = alias
	pool := workerIndexes{link: link, sources: map[mountKey]*mountIndex{key: idx}}
	idx.publish(diskBatch{Entries: []diskStat{
		{Name: "projects", Kind: "directory", Inode: 1},
		{Name: "models", Kind: "directory", Inode: 2},
	}, Complete: true})
	idx.publish(diskBatch{Commit: true})
	projects, models := idx.tree.find("projects"), idx.tree.find("models")
	finish := func(samples ...tallySample) {
		t.Helper()
		if err := pool.consume(link, diskBatch{Tally: samples}); err != nil {
			t.Fatal(err)
		}
	}
	if req := a.next(); len(req.Paths) != 1 || req.Paths[0].Path != "" {
		t.Fatal(req)
	}
	finish(tallySample{Watch: 1, Dirs: map[string]uint64{"projects": 1, "models": 2}})
	dirs := map[string]uint64{}
	for i := range 16 {
		dirs[fmt.Sprintf("exp%d", i)] = uint64(i + 3)
	}
	var samples []tallySample
	for _, p := range a.next().Paths {
		if p.Path == "projects" {
			samples = append(samples, tallySample{Watch: 2, Dirs: dirs})
		} else {
			samples = append(samples, tallySample{Watch: 3, Direct: 512})
		}
	}
	finish(samples...)
	if projects.pending == 0 || models.total != 512 {
		t.Fatal(projects, models)
	}
	samples = nil
	seen := map[string]bool{}
	for i, p := range a.next().Paths {
		if seen[p.Path] || !strings.HasPrefix(p.Path, "projects/exp") {
			t.Fatal("repeated path", p)
		}
		seen[p.Path] = true
		samples = append(samples, tallySample{Watch: i + 4, Direct: 4096})
	}
	finish(samples...)
	if len(seen) != 16 || a.next() != nil || projects.total != 16*4096 || projects.pending != 0 {
		t.Fatal(seen, projects)
	}
	unchanged := idx.version("models")
	a.invalidate([]int{4, 4})
	if len(a.next().Paths) != 1 {
		t.Fatal("duplicate read")
	}
	links := map[fileKey]int64{{Device: 1, Inode: 70}: 1024}
	finish(tallySample{Watch: 4, Direct: 8192, Links: links})
	if projects.total != 17*4096+1024 || idx.version("models") != unchanged {
		t.Fatal(projects, models)
	}
	a.invalidate([]int{3})
	a.next()
	finish(tallySample{Watch: 3, Direct: 512, Links: links})
	a.invalidate([]int{4})
	a.next()
	finish(tallySample{Watch: 4, Direct: 8192})
	if projects.total != 17*4096 || models.total != 1536 || idx.tree.root.total != a.roots[key.source].bytes {
		t.Fatal("link ownership transfer missed a branch", projects, models)
	}
}

func TestNestedMountDoesNotShareAcrossPartitions(t *testing.T) {
	resources := []diskResource{
		{path: "/work", mount: "/", alias: "/mnt/a", id: "a"},
		{path: "/work/data/projects", mount: "/work/data", alias: "/mnt/b", id: "b"},
	}
	a := newTally()
	a.start(resources)
	for _, dir := range a.roots {
		a.update(dir, tallySample{Watch: 1, Direct: 64})
	}
	view := a.overview(&workspaceSession{resources: resources}, []Filesystem{{Mount: "/"}, {Mount: "/work/data"}}, map[string]string{"a": "alice", "b": "bob"}, "")
	g := view.Disks[1].byName["owner/bob"]
	if g == nil || g.Allocated != 64 {
		t.Fatal("non-recursive mount leaked into another partition", view.Disks[1].Groups)
	}
}

func TestBusyDirectoriesLeaveRoomForBaseline(t *testing.T) {
	a := newTally()
	for i := range 16 {
		name := fmt.Sprint(i)
		a.addRoot("/"+name, name)
	}
	a.next()
	samples := make([]tallySample, 16)
	ids := make([]int, 16)
	for i := range samples {
		samples[i].Watch = i + 1
		ids[i] = i + 1
	}
	a.complete(samples)
	a.addRoot("/new", "new")
	a.invalidate(ids)
	for _, p := range a.next().Paths {
		if p.Alias == "new" {
			return
		}
	}
	t.Fatal("hot roots starved initial traversal")
}

func TestWatchReusedWithinBatchIsNotRetired(t *testing.T) {
	a := newTally()
	a.addRoot("/one", "one")
	a.addRoot("/two", "two")
	a.next()
	a.complete([]tallySample{{Watch: 10}, {Watch: 11}})
	a.invalidate([]int{10, 11})
	a.next()
	a.complete([]tallySample{{Watch: 12}, {Watch: 10}})
	next := a.next()
	if next == nil || len(next.Retire) != 1 || next.Retire[0] != 11 {
		t.Fatal("retiring a live watch", next)
	}
	a.invalidate([]int{10})
	if req := a.next(); len(req.Paths) != 1 || req.Paths[0].Alias != "two" {
		t.Fatal(req)
	}
}
