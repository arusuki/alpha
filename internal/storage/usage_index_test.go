package storage

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPhysicalAttributionAndPrivacy(t *testing.T) {
	resources := []diskResource{
		{path: "/models", alias: "/mnt/one", kind: resourceMount, mount: "/", id: "container-a"},
		{path: "/models", alias: "/mnt/two", kind: resourceMount, mount: "/", id: "container-b"},
		{path: "/models/team", alias: "/mnt/team", kind: resourceMount, mount: "/", id: "container-c"},
		{path: "/image", alias: "/mnt/layer", kind: resourceImageLayer, mount: "/"},
		{path: "/data/user", alias: "/mnt/user", kind: resourceMount, destination: "/private", mount: "/data", id: "container-c"},
		{path: "/data/other", alias: "/mnt/other", kind: resourceWritableLayer, mount: "/data", id: "123456789abc"},
	}
	a := newTally()
	a.start(resources)
	if len(a.roots) != 5 {
		t.Fatal("same directory counted twice")
	}
	for path, n := range a.roots {
		s := tallySample{Direct: 100}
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

func TestNestedMountDoesNotShareAcrossPartitions(t *testing.T) {
	resources := []diskResource{
		{path: "/work", mount: "/", alias: "/mnt/a", id: "a"},
		{path: "/work/data/projects", mount: "/work/data", alias: "/mnt/b", id: "b"},
	}
	a := newTally()
	a.start(resources)
	for _, dir := range a.roots {
		a.update(dir, tallySample{Direct: 64})
	}
	view := a.overview(&workspaceSession{resources: resources}, []Filesystem{{Mount: "/"}, {Mount: "/work/data"}}, map[string]string{"a": "alice", "b": "bob"}, "")
	g := view.Disks[1].byName["owner/bob"]
	if g == nil || g.Allocated != 64 {
		t.Fatal("non-recursive mount leaked into another partition", view.Disks[1].Groups)
	}
}

func TestTallyRoundsAndHardLinkOwnership(t *testing.T) {
	r := []diskResource{
		{path: "/a", alias: "/mnt/a", kind: resourceWritableLayer, mount: "/", id: "a"},
		{path: "/b", alias: "/mnt/b", kind: resourceContainerLog, mount: "/", id: "b"},
	}
	a := newTally()
	a.start(r)
	if count := len(a.next(time.Now())); count != 2 {
		t.Fatal(count)
	}
	links := map[fileKey]int64{{3, 10}: 4096}
	a.complete([]tallySample{{Direct: 512, Links: links}, {Direct: 512, Links: links}})
	view := func() *usageDisk {
		return a.overview(&workspaceSession{resources: r}, []Filesystem{{Mount: "/", Used: 10000}}, map[string]string{"a": "alice", "b": "bob"}, "").Disks[0]
	}
	disk := view()
	if disk.Difference != 4880 || disk.byName["shared/跨用户共享"].Allocated != 4096 {
		t.Fatal(disk)
	}
	na := a.roots["/a"]
	a.update(na, tallySample{Direct: 512})
	disk = view()
	if disk.Difference != 4880 || disk.byName["owner/bob"].Allocated != 4608 {
		t.Fatal("link not transferred", disk)
	}
	a.update(na, tallySample{Direct: 512, Dirs: map[string]uint64{"deep": 7}})
	if view().Pending != 1 {
		t.Fatal("unmeasured directory was shown as complete")
	}
	a.update(na.children["deep"], tallySample{Issue: scanRead})
	if view().Gaps != 1 {
		t.Fatal("missing coverage not reported")
	}
	a.update(na, tallySample{Direct: 512})
	if disk = view(); disk.Gaps != 0 || disk.Difference != 4880 {
		t.Fatal("removal", disk)
	}
}

func TestMountPlanExcludesFilesystemRootAndMergedLayer(t *testing.T) {
	target := inspectedTarget{ID: "alpha", Name: "hidden", Status: "running", Driver: map[string]string{"MergedDir": "/docker/merged", "UpperDir": "/docker/diff", "LowerDir": "/layers/base/diff"}, LogPath: "/logs/id/output.log"}
	target.Mounts = append(target.Mounts, struct{ Type, Source, Destination string }{"bind", "/data", "/data"})
	plan := workspacePlan{targets: []workspaceTarget{target.target()}}
	plan.prepareMounts([]Filesystem{{Mount: "/"}, {Mount: "/data"}}, nil)
	if len(plan.resources) != 3 {
		t.Fatal(plan.resources)
	}
	for _, r := range plan.resources {
		if r.path == "/data" || r.path == "/docker/merged" {
			t.Fatal(r)
		}
	}
}

func TestVisibleLinksAcrossFoldAndPhysicalRoots(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/data", alias: "/mnt/d", id: "a"}})
	a.addBrowserRoot("/merged", "/mnt/m")
	root := a.roots["/data"]
	links := map[fileKey]int64{{Device: 1, Inode: 17}: 4096}
	a.update(a.roots["/merged"], tallySample{Links: links})
	a.update(root, tallySample{Dirs: map[string]uint64{"x": 1, "y": 2}})
	a.update(root.children["x"], tallySample{Links: links})
	a.update(root.children["y"], tallySample{Links: links})
	if root.bytes != 4096 || a.roots["/merged"].bytes != 4096 {
		t.Fatal("browser stole physical attribution")
	}
	idx := newMountIndex()
	refreshTestPage(idx, "", diskStat{Name: "x", Kind: "directory", Inode: 1}, diskStat{Name: "y", Kind: "directory", Inode: 2})
	idx.rollup(root)
	if idx.tree.root.total != 4096 {
		t.Fatal("folded total")
	}
	refreshTestPage(idx, "y", diskStat{Name: ".", Kind: "directory", Inode: 2}, diskStat{Name: "file", Kind: "file", Device: 1, Inode: 17, Bytes: 4096})
	idx.rollup(root)
	if idx.tree.root.total != 4096 || idx.tree.find("x").total != 0 {
		t.Fatal("visible file charged twice")
	}
}

func TestRollupUpdatesEachViewOfSharedSource(t *testing.T) {
	a := newTally()
	a.addBrowserRoot("/data", "/mnt/data")
	root := a.roots["/data"]
	a.update(root, tallySample{Dirs: map[string]uint64{"sub": 7}})
	views := []*mountIndex{newMountIndex(), newMountIndex()}
	for _, idx := range views {
		refreshTestPage(idx, "", diskStat{Name: "sub", Kind: "directory", Inode: 7})
		idx.rollup(root)
	}
	for _, size := range []int64{4096, 512} {
		a.update(root.children["sub"], tallySample{Direct: size})
		for i, idx := range views {
			idx.rollup(root)
			if got := idx.tree.root.total; got != size {
				t.Fatalf("view %d has %d bytes, want %d", i, got, size)
			}
			revision := idx.tree.revision
			idx.rollup(root)
			if idx.tree.revision != revision {
				t.Fatal("unchanged lane triggered another rollup")
			}
		}
	}
}

func TestFailedDirectoryRetainsCreditUntilRecovery(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/data", alias: "/mnt/d"}})
	root := a.roots["/data"]
	a.update(root, tallySample{Direct: 512})
	a.update(root, tallySample{Issue: scanRead})
	if root.gaps != 1 || root.bytes != 512 {
		t.Fatal(root)
	}
	a.update(root, tallySample{Direct: 1024})
	if root.gaps != 0 || root.bytes != 1024 {
		t.Fatal(root)
	}
}

func TestSharedLinkChargesFollowOwnersAndNames(t *testing.T) {
	s := &workspaceSession{resources: []diskResource{
		{path: "/a", alias: "/mnt/a", mount: "/", id: "a"},
		{path: "/b", alias: "/mnt/b", mount: "/", id: "b"},
		{path: "/c", alias: "/mnt/c", mount: "/", id: "c"},
	}}
	a := newTally()
	a.start(s.resources)
	owners := map[string]string{"a": "alice", "b": "bob", "c": "bob"}
	size := int64(4096)
	view := func(member, group string) {
		t.Helper()
		d := a.overview(s, []Filesystem{{Mount: "/", Used: uint64(size)}}, owners, member).Disks[0]
		if g := d.byName[group]; d.Difference != 0 || g == nil || g.Allocated != size {
			t.Fatalf("wrong hard link attribution for %q in %s: %+v", member, group, d)
		}
	}
	link := func(path string) {
		a.update(a.roots[path], tallySample{Links: map[fileKey]int64{{1, 2}: size}})
	}
	link("/a")
	link("/b")
	link("/c")
	view("", "shared/跨用户共享")
	link("/a")
	if a.charges.shared == nil {
		t.Fatal("unchanged links invalidated shared credits")
	}
	view("b", "shared/跨用户共享")
	owners["a"] = "bob"
	view("a", "owner/bob")
	owners["a"] = "alice"
	view("a", "shared/跨用户共享")
	size *= 2
	link("/c")
	view("", "shared/跨用户共享")
	a.update(a.roots["/a"], tallySample{})
	view("a", "owner/bob")
	view("", "owner/bob")
}
