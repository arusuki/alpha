package storage

import (
	"context"
	"slices"
	"testing"
	"time"
)

func refreshTestPage(idx *mountIndex, path string, entries ...diskStat) {
	idx.refresh(&scanJob{view: idx, path: path}, tallySample{Entries: entries})
}

func TestIndexesSharedByWorkerNotSession(t *testing.T) {
	p, d := workspacePlatform(t)
	open := func() string {
		return p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)["session"].(string)
	}
	id := open()
	node := &p.api.workspaceNode
	target := node.current.Load().Targets[0]
	key := target.key(target.Sources[0])
	idx := node.indexes.get(id, key, true)
	refreshTestPage(idx, "", []diskStat{{Name: "weights", Inode: 1, Kind: "file", Bytes: 1024}}...)
	q := object{"action": "list", "container": target.ID, "session": id}
	first := p.Expect(200, "POST", workspaceRoute, q, nil)
	q["session"] = p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil)["session"]
	second := p.Expect(200, "POST", workspaceRoute, q, nil)
	if second["revision"] != first["revision"] || second["measurement"].(object)["allocated"] != float64(1024) {
		t.Fatal(second)
	}
	q["after"] = first["revision"]
	q["expand"] = true
	p.Expect(400, "POST", workspaceRoute, q, nil)
	delete(q, "expand")
	d.started[target.ID] = "replaced"
	next := p.Expect(201, "POST", workspaceRoute, object{"action": "sync", "session": id}, nil)
	p.Expect(409, "POST", workspaceRoute, q, nil)
	if node.indexes.get(next["session"].(string), key, false) != nil {
		t.Fatal("retained a replaced container's root")
	}
}

func TestTreeIncrementalHardLinksAndMoves(t *testing.T) {
	idx := newMountIndex()
	refreshTestPage(idx, "", []diskStat{{Name: "a", Kind: "directory", Inode: 1}, {Name: "b", Kind: "directory", Inode: 2}, {Name: "c", Kind: "directory", Inode: 3}}...)
	for _, name := range []string{"a", "b"} {
		refreshTestPage(idx, name, []diskStat{{Name: "link", Kind: "file", Inode: 5, Bytes: 512}}...)
	}
	tree := idx.tree
	if tree.root.total != 512 || tree.root.pending != 1 {
		t.Fatal(tree.root)
	}
	untouched := idx.version("c")
	changed := idx.version("a")
	var sample tallySample
	sample.merge(tallySample{More: true, Entries: []diskStat{{Name: "link", Kind: "file", Inode: 5, Bytes: 4096}}})
	if tree.root.total != 512 {
		t.Fatal("partial write")
	}
	sample.merge(tallySample{})
	idx.refresh(&scanJob{path: "b", view: idx}, sample)
	if tree.root.total != 4096 || idx.version("c") != untouched || idx.version("a") == changed {
		t.Fatal(tree.root)
	}
	refreshTestPage(idx, "a", diskStat{Name: "moved", Kind: "directory", Inode: 2})
	refreshTestPage(idx, "", diskStat{Name: "a", Kind: "directory", Inode: 1})
	refreshTestPage(idx, "a/moved", diskStat{Name: "link", Kind: "file", Inode: 5, Bytes: 4096})
	if tree.root.total != 4096 || tree.find("a/moved").total != 4096 || tree.find("b") != nil {
		t.Fatal(tree.root)
	}
	idx.fail("interrupted")
	if !slices.Equal(idx.restore, []string{"a", "a/moved"}) {
		t.Fatal(idx.restore)
	}
}

func TestWaitForRevisionOnlyWakesAffectedPath(t *testing.T) {
	idx := newMountIndex()
	refreshTestPage(idx, "", []diskStat{{Name: "one", Kind: "directory", Inode: 1}, {Name: "two", Kind: "directory", Inode: 2}}...)
	version := idx.version("one")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- idx.wait(ctx, "one", version) }()
	file := diskStat{Name: "new", Kind: "file", Inode: 4, Bytes: 512}
	refreshTestPage(idx, "two", file)
	select {
	case <-done:
		t.Fatal("sibling change caused refresh")
	case <-time.After(20 * time.Millisecond):
	}
	refreshTestPage(idx, "one", file)
	if !<-done {
		t.Fatal("missed notification")
	}
	if !idx.wait(ctx, "one", version) {
		t.Fatal("missed write before subscribe")
	}
}

func TestSourceIsolation(t *testing.T) {
	a, b := workspaceTarget{ID: "a", started: "before"}, workspaceTarget{ID: "b", started: "now"}
	src := workspaceSource{source: "/srv/models", Destination: "/workspace"}
	if a.key(src) != b.key(src) {
		t.Fatal("same backing directory counted twice")
	}
	src.Destination = "/"
	if a.key(src) == b.key(src) {
		t.Fatal("shared different merged mounts")
	}
}

func TestRestoreWaitsForCompleteParent(t *testing.T) {
	key := mountKey{source: "/a"}
	link := &indexLink{aliases: map[mountKey]string{key: "/mnt/a"}, tally: newTally()}
	idx := link.browse(key, []string{"wide", "wide/inside"})
	run := func(s tallySample) {
		req := link.tally.next(time.Now())
		if len(req) != 1 || !link.tally.complete([]tallySample{s}) {
			t.Fatal(req)
		}
	}
	run(tallySample{Entries: []diskStat{{Name: "wide", Kind: "directory", Inode: 1}}})
	run(tallySample{More: true, Entries: []diskStat{{Name: ".", Kind: "directory", Inode: 1}}})
	if idx.pages["wide/inside"] != nil {
		t.Fatal("child launched early")
	}
	run(tallySample{Entries: []diskStat{{Name: "inside", Kind: "directory", Inode: 2}}})
	run(tallySample{Entries: []diskStat{{Name: ".", Kind: "directory", Inode: 2, Bytes: 4096}}})
	if n := idx.tree.find("wide/inside"); n == nil || !n.expanded || n.total != 4096 {
		t.Fatal(n)
	}
}
