package storage

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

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
	node.indexes.mu.Lock()
	merged := node.indexes.link.tally.roots[key.source]
	node.indexes.mu.Unlock()
	if key.instance == "" || merged != nil {
		t.Fatal("browsing a merged root started a second physical traversal")
	}
	idx.publish(diskBatch{Entries: []diskStat{{Name: "weights", Inode: 1, Kind: "file", Bytes: 1024}}, Complete: true})
	if !idx.publish(diskBatch{Commit: true}) {
		t.Fatal("initial view needs directory subtotals")
	}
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
	idx.publish(diskBatch{Entries: []diskStat{{Name: "a", Kind: "directory", Inode: 1}, {Name: "b", Kind: "directory", Inode: 2}, {Name: "c", Kind: "directory", Inode: 3}}, Complete: true})
	for _, name := range []string{"a", "b"} {
		idx.publish(diskBatch{Directory: name, Entries: []diskStat{{Name: "link", Kind: "file", Inode: 5, Bytes: 512}}, Complete: true})
	}
	idx.publish(diskBatch{Commit: true})
	tree := idx.tree
	if tree.root.total != 512 || tree.root.pending != 1 {
		t.Fatal(tree.root)
	}
	untouched := idx.version("c")
	changed := idx.version("a")
	idx.publish(diskBatch{Directory: "b", Entries: []diskStat{{Name: "link", Kind: "file", Inode: 5, Bytes: 4096}}})
	if tree.root.total != 512 {
		t.Fatal("partially published write")
	}
	if idx.publish(diskBatch{Commit: true}) {
		t.Fatal("file write requested a full tree rollup")
	}
	if tree.root.total != 4096 || idx.version("c") != untouched || idx.version("a") == changed {
		t.Fatal(tree.root)
	}
	idx.publish(diskBatch{Directory: "a", Entries: []diskStat{{Name: "link"}}})
	idx.publish(diskBatch{MoveFrom: "b", MoveTo: "a/moved"})
	idx.publish(diskBatch{Commit: true})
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
	idx.publish(diskBatch{Entries: []diskStat{{Name: "one", Kind: "directory", Inode: 1}, {Name: "two", Kind: "directory", Inode: 2}}, Complete: true})
	idx.publish(diskBatch{Commit: true})
	version := idx.version("one")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() { done <- idx.wait(ctx, "one", version) }()
	file := diskStat{Name: "new", Kind: "file", Inode: 4, Bytes: 512}
	idx.publish(diskBatch{Directory: "two", Entries: []diskStat{file}})
	idx.publish(diskBatch{Commit: true})
	select {
	case <-done:
		t.Fatal("sibling change caused refresh")
	case <-time.After(20 * time.Millisecond):
	}
	idx.publish(diskBatch{Directory: "one", Entries: []diskStat{file}})
	idx.publish(diskBatch{Commit: true})
	if !<-done {
		t.Fatal("missed notification")
	}
	if !idx.wait(ctx, "one", version) {
		t.Fatal("missed write before subscribe")
	}
}

func TestOverflowAndSourceIsolation(t *testing.T) {
	var watcher indexMonitor
	var buf [unix.SizeofInotifyEvent]byte
	binary.NativeEndian.PutUint32(buf[4:], unix.IN_Q_OVERFLOW)
	if watcher.collect(buf[:], nil) != errEventsLost {
		t.Fatal("queue overflow ignored")
	}
	a, b := workspaceTarget{ID: "a", started: "before"}, workspaceTarget{ID: "b", started: "now"}
	src := workspaceSource{source: "/srv/models", Destination: "/workspace"}
	if a.key(src) != b.key(src) {
		t.Fatal("same backing directory watched twice")
	}
	src.Destination = "/"
	if a.key(src) == b.key(src) {
		t.Fatal("shared different merged mounts")
	}
}

func TestOverlappingMountsShareOneKernelWatch(t *testing.T) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	monitor := &indexMonitor{fd: fd, byID: map[int]map[*diskWatcher]*watchedDirectory{}}
	outer := &diskWatcher{indexMonitor: monitor, root: "/mnt/test/workspace"}
	inner := &diskWatcher{indexMonitor: monitor, root: "/mnt/test/data"}
	root := t.TempDir()
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	a := outer.add(dir, "nested", 1)
	b := inner.add(dir, "", 1)
	if a.wd < 0 || a.wd != b.wd || len(monitor.byID) != 1 {
		t.Fatal("expected one kernel watch")
	}
	notify := func(name string) map[*diskWatcher]*watchEvents {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		n, err := unix.Read(fd, buf)
		if err != nil {
			t.Fatal(err)
		}
		events := map[*diskWatcher]*watchEvents{}
		if err = monitor.collect(buf[:n], events); err != nil {
			t.Fatal(err)
		}
		return events
	}
	events := notify("first")
	if len(events) != 2 || !events[outer].dirty[a]["first"] || !events[inner].dirty[b]["first"] {
		t.Fatal("change did not reach both cached directories")
	}
	outer.remove(a)
	events = notify("second")
	if len(events) != 1 || events[inner] == nil || !events[inner].dirty[b]["second"] {
		t.Fatal("removing one reference dropped the other watch")
	}
	inner.remove(b)
	if len(monitor.byID) != 0 {
		t.Fatal("unreferenced watch retained")
	}
}
