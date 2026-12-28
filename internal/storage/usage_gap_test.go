package storage

import (
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestVanishedQueuedDirectoryReleasesLinksAndGaps(t *testing.T) {
	s := &workspaceSession{resources: []diskResource{
		{path: "/a", alias: "/mnt/a", mount: "/", id: "a"},
		{path: "/b", alias: "/mnt/b", mount: "/", id: "b"},
		{path: "/c", alias: "/mnt/c", mount: "/", id: "c"},
	}}
	a := newTally()
	a.start(s.resources)
	owners := map[string]string{"a": "alice", "b": "bob", "c": "charlie"}
	key := fileKey{1, 17}
	link := tallySample{Links: map[fileKey]int64{key: 4096}}
	parent := tallySample{Dirs: map[string]uint64{"tmp": 1}}
	temp := tallySample{Inode: 1, Direct: 512, Dirs: map[string]uint64{"deep": 2}}
	samples := map[string]tallySample{
		"/mnt/a": parent, "/mnt/a/tmp": temp, "/mnt/a/tmp/deep": link,
		"/mnt/b": {}, "/mnt/c": {},
	}
	check := func(want int64, names, vanished int, gaps map[string]int) *usageDisk {
		t.Helper()
		pollRoots(t, a, samples)
		disk := a.overview(s, []Filesystem{{Mount: "/", Used: 10000}}, owners, "").Disks[0]
		count := 0
		if f := a.files[key]; f != nil {
			count = len(f.names)
		}
		if disk.Pending != 0 || disk.Difference != 10000-want || count != names || disk.VanishedDirectories != vanished || !maps.Equal(disk.GapReasons, gaps) || disk.Gaps != len(gaps) {
			t.Fatalf("wrong credits or coverage %+v, hard links %d", disk, count)
		}
		return disk
	}
	check(4608, 1, 0, nil)
	samples["/mnt/b"], samples["/mnt/c"] = link, link
	d := check(4608, 3, 0, nil)
	if d.byName["shared/跨用户共享"].Allocated != 4096 {
		t.Fatal("one inode with three references must be shared once")
	}
	samples["/mnt/a/tmp/deep"] = tallySample{Issue: scanAccess}
	check(4608, 3, 0, map[string]int{"access": 1})
	delete(samples, "/mnt/a/tmp/deep")
	samples["/mnt/a/tmp"] = tallySample{Issue: scanGone}
	d = check(4096, 2, 1, nil)
	if d.byName["shared/跨用户共享"].Allocated != 4096 || a.roots["/a"].children["tmp"] != nil {
		t.Fatal("lost or double-counted surviving links")
	}
	// One remaining name now has st_nlink=1, then disappears and reappears.
	delete(samples, "/mnt/a/tmp")
	samples["/mnt/a"], samples["/mnt/b"], samples["/mnt/c"] = tallySample{}, tallySample{Direct: 4096}, tallySample{}
	if d = check(4096, 0, 0, nil); d.byName["owner/bob"].Allocated != 4096 || len(a.files) != 0 {
		t.Fatal("last name retained a stale shared credit")
	}
	samples["/mnt/b"] = tallySample{}
	check(0, 0, 0, nil)
	samples["/mnt/a"], samples["/mnt/a/tmp"], samples["/mnt/a/tmp/deep"] = parent, temp, link
	samples["/mnt/b"] = link
	check(4608, 2, 0, nil)
	samples["/mnt/b"] = tallySample{}
	check(4608, 1, 0, nil)
	samples["/mnt/a/tmp"] = tallySample{Issue: scanGone}
	delete(samples, "/mnt/a/tmp/deep")
	check(0, 0, 1, nil)
}

func TestRootLossIsAGapAndReasonsArePrivate(t *testing.T) {
	s := &workspaceSession{Changed: true, resources: []diskResource{
		{path: "/private/root", alias: "/mnt/root", mount: "/", id: "a"},
		{path: "/private/other", mount: "/", kind: resourceHostPath, charge: sourceGroup{"host", "隐私标签"}, issue: scanAccess},
		{path: "/private/old", mount: "/", missing: true},
	}}
	a := newTally()
	a.start(s.resources)
	disks := []Filesystem{{Mount: "/", Used: 1024}}
	owners := map[string]string{"a": "alice"}
	samples := map[string]tallySample{"/mnt/root": {Direct: 512}}
	pollRoots(t, a, samples)
	for _, tc := range []struct {
		issue  scanIssue
		reason string
	}{{scanGone, "mount"}, {scanPath, "path"}, {scanRead, "read"}, {scanOK, ""}} {
		samples["/mnt/root"] = tallySample{Issue: tc.issue, Direct: 256}
		pollRoots(t, a, samples)
		d := a.overview(s, disks, owners, "").Disks[0]
		want := map[string]int{"changed": 1, "access": 1}
		bytes := int64(256)
		if tc.issue != scanOK {
			want[tc.reason]++
			bytes = 512
		}
		if d.Gaps != len(want) || d.Missing != 1 || !maps.Equal(d.GapReasons, want) || d.VanishedDirectories != 0 || d.byName["owner/alice"].Allocated != bytes {
			t.Fatal("wrong failure transition", tc, d)
		}
		member := a.overview(s, disks, owners, "a").Disks[0]
		raw, _ := json.Marshal(member)
		if member.Gaps != d.Gaps || member.Difference != d.Difference || strings.Contains(string(raw), "gap_reasons") || strings.Contains(string(raw), "隐私标签") || strings.Contains(string(raw), "/private") {
			t.Fatal("wrong member response", string(raw))
		}
	}
}

func TestDirectoryReplacementDropsOldSubtree(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/data", alias: "/mnt/data"}})
	root := a.roots["/data"]
	a.update(root, tallySample{Dirs: map[string]uint64{"hot": 1}})
	hot := root.children["hot"]
	a.update(hot, tallySample{Inode: 1, Direct: 32, Dirs: map[string]uint64{"leaf": 2}})
	leaf := hot.children["leaf"]
	a.update(leaf, tallySample{Direct: 1024, Links: map[fileKey]int64{{1, 3}: 4096}})
	a.update(hot, tallySample{Inode: 4, Direct: 64, Dirs: map[string]uint64{"leaf": 2}})
	if hot.inode != 4 || !leaf.dead || root.bytes != 64 || len(a.files) != 0 || root.pending != 1 {
		t.Fatal("old credits survived inode replacement", root)
	}
	a.update(leaf, tallySample{Direct: 8192})
	a.update(hot.children["leaf"], tallySample{Direct: 512})
	if root.bytes != 576 || root.pending != 0 {
		t.Fatal("stale response affected replacement", root)
	}
}

func TestVanishedBrowserPagePreservesSurvivingLink(t *testing.T) {
	idx := newMountIndex()
	refreshTestPage(idx, "", diskStat{Name: "x", Kind: "directory", Inode: 1}, diskStat{Name: "y", Kind: "directory", Inode: 2})
	for _, name := range []string{"x", "y"} {
		refreshTestPage(idx, name, diskStat{Name: "copy", Kind: "file", Device: 1, Inode: 4, Bytes: 512})
	}
	idx.refresh(&scanJob{path: "x"}, tallySample{Issue: scanGone})
	if idx.tree.find("x") != nil || idx.tree.find("y").total != 512 || idx.tree.root.total != 512 || idx.tree.root.errors != 0 {
		t.Fatal("stale browser page or missing credit")
	}
	idx.refresh(&scanJob{}, tallySample{Issue: scanMount})
	if idx.ready || idx.failure == "" {
		t.Fatal("missing mount reported as an empty listing")
	}
}

func TestVanishedBrowserPageRestoresFoldedLink(t *testing.T) {
	for _, first := range []string{"opened", "folded"} {
		t.Run(first, func(t *testing.T) {
			a := newTally()
			a.start([]diskResource{{path: "/work", alias: "/mnt/work", id: "a"}})
			root := a.roots["/work"]
			a.update(root, tallySample{Dirs: map[string]uint64{"opened": 1, "folded": 2}})
			link := tallySample{Links: map[fileKey]int64{{1, 91}: 4096}}
			a.update(root.children[first], link)
			for name, dir := range root.children {
				if name != first {
					a.update(dir, link)
				}
			}
			idx := newMountIndex()
			refreshTestPage(idx, "", diskStat{Name: "opened", Kind: "directory", Inode: 1}, diskStat{Name: "folded", Kind: "directory", Inode: 2})
			refreshTestPage(idx, "opened", diskStat{Name: "copy", Kind: "file", Device: 1, Inode: 91, Bytes: 4096})
			idx.rollup(root)
			if idx.tree.root.total != 4096 || idx.tree.find("folded").total != 0 {
				t.Fatal("visible name should receive the only credit")
			}
			// The page refreshes before the next physical pass.
			idx.refresh(&scanJob{path: "opened"}, tallySample{Issue: scanGone})
			idx.rollup(root)
			if idx.tree.root.total != 4096 || idx.tree.find("folded").total != 4096 {
				t.Fatal("the remaining name in the folded directory lost its credit")
			}
			a.update(root.children["opened"], tallySample{Issue: scanGone})
			idx.rollup(root)
			if idx.tree.root.total != 4096 || root.bytes != 4096 {
				t.Fatal("physical reconciliation counted the inode twice")
			}
		})
	}
}

func TestFailedFoldedDirectoryKeepsOneLinkCredit(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/work", alias: "/mnt/work", id: "a"}})
	root := a.roots["/work"]
	a.update(root, tallySample{Dirs: map[string]uint64{"x": 1, "y": 2}})
	links := map[fileKey]int64{{1, 91}: 4096}
	a.update(root.children["x"], tallySample{Direct: 512, Links: links})
	a.update(root.children["y"], tallySample{Links: links})
	idx := newMountIndex()
	refreshTestPage(idx, "", diskStat{Name: "x", Kind: "directory", Inode: 1}, diskStat{Name: "y", Kind: "directory", Inode: 2})
	check := func(x, y int64, errors int) {
		t.Helper()
		idx.rollup(root)
		tree := idx.tree
		if root.bytes != 4608 || tree.root.total != root.bytes || tree.find("x").total != x || tree.find("y").total != y || tree.root.errors != errors {
			t.Fatalf("physical=%d browser=%d x=%d y=%d errors=%d", root.bytes, tree.root.total, tree.find("x").total, tree.find("y").total, tree.root.errors)
		}
	}
	check(4608, 0, 0)
	idx.refresh(&scanJob{path: "x"}, tallySample{Issue: scanAccess})
	a.update(root.children["x"], tallySample{Issue: scanAccess})
	check(4608, 0, 1)
	refreshTestPage(idx, "y", diskStat{Name: ".", Kind: "directory", Inode: 2}, diskStat{Name: "link", Kind: "file", Device: 1, Inode: 91, Bytes: 4096})
	check(512, 4096, 1)
	refreshTestPage(idx, "y", diskStat{Name: ".", Kind: "directory", Inode: 2})
	check(4608, 0, 1)
	refreshTestPage(idx, "x", diskStat{Name: ".", Kind: "directory", Inode: 1, Bytes: 512}, diskStat{Name: "link", Kind: "file", Device: 1, Inode: 91, Bytes: 4096})
	check(4608, 0, 0)
}

func TestScanIssuesAndPathBoundaries(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want scanIssue
	}{{unix.EACCES, scanAccess}, {unix.EPERM, scanAccess}, {unix.ENOTDIR, scanPath}, {unix.ELOOP, scanPath}, {unix.EIO, scanRead}} {
		if got := scanFailure(&os.PathError{Op: "read", Path: "sensitive", Err: tc.err}, scanRead); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	for _, path := range []string{"..", "/etc", "x/../y", "./x", "./", "x//y", "x\x00y"} {
		if (tallyPath{Alias: "/mnt/one", Path: path}).valid() {
			t.Fatal("unsafe physical path", path)
		}
	}
	for _, path := range []string{"raw-\xff", strings.Repeat("abc/", 1025) + "deep"} {
		if !(tallyPath{Alias: "/mnt/one", Path: path}).valid() || (tallyPath{Alias: "/mnt/one", Path: path, Details: true}).valid() {
			t.Fatal("physical and client path policies mixed")
		}
	}
	for _, alias := range []string{"/etc", "/mnt/x/../../etc", "/opt/alpha-usage/3"} {
		if (tallyPath{Alias: alias, Details: true}).valid() {
			t.Fatal("host source visible to browser", alias)
		}
	}
	if _, kind := browserName("", "raw-\xff", "directory"); kind != "unavailable" {
		t.Fatal("invalid UTF-8 name was navigable")
	}
	var sample tallySample
	sample.merge(tallySample{Issue: scanAccess, More: true})
	sample.merge(tallySample{Direct: 123})
	if sample.Issue != scanAccess || batchPause(time.Millisecond, []tallySample{sample}) != scanPause {
		t.Fatal("partial failure was masked")
	}
}

func TestUnknownIssueRejectsEntireBatch(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/a", alias: "/mnt/a"}, {path: "/b", alias: "/mnt/b"}})
	if len(a.next(time.Now())) != 2 {
		t.Fatal("expected two cursors")
	}
	before, changed := a.revision, a.changed
	if a.complete([]tallySample{{Direct: 512}, {Issue: scanIssue(255)}}) {
		t.Fatal("unknown scan issue accepted")
	}
	if a.revision != before || a.changed != changed || a.cycle.fragments != 0 || len(a.flight) != 2 {
		t.Fatal("invalid batch changed scan progress")
	}
	for _, root := range a.roots {
		if root.bytes != 0 || root.ready || root.pending != 1 || root.lane.busy != 1 {
			t.Fatal("invalid batch partially published", root)
		}
	}
	a.interrupt()
	pollRoots(t, a, map[string]tallySample{"/mnt/a": {Direct: 1024}, "/mnt/b": {Direct: 512}})
	if a.roots["/a"].bytes != 1024 || a.roots["/b"].bytes != 512 {
		t.Fatal("retry failed after protocol error")
	}
}
