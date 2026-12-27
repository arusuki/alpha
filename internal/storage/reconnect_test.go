package storage

import (
	"context"
	"encoding/gob"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestInterruptedCursorsKeepPublishedWork(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/a", alias: "/mnt/a"}, {path: "/b", alias: "/mnt/b"}})
	dirs := map[string]uint64{}
	for i := range cursorCount + 3 {
		dirs[fmt.Sprint(i)] = uint64(i + 1)
	}
	a.next(time.Now())
	a.complete([]tallySample{{Direct: 64, Dirs: dirs}, {Links: map[fileKey]int64{{1, 7}: 1024}}})
	for range 2 {
		samples := make([]tallySample, len(a.next(time.Now())))
		for i := range samples {
			samples[i] = tallySample{Direct: 3000, More: true}
		}
		a.complete(samples)
	}
	a.next(time.Now())
	a.interrupt()
	root := a.roots["/a"]
	if len(a.flight) != 0 || root.lane.busy != cursorCount-interactiveSlots || root.pending != len(dirs) || root.bytes != 64 {
		t.Fatal("unfinished cursors changed the published index", root)
	}
	seen := map[string]bool{}
	for len(seen) < len(dirs) {
		req := a.next(time.Now())
		if len(req) == 0 {
			t.Fatal("interrupted scan stopped early")
		}
		samples := make([]tallySample, len(req))
		for i, request := range req {
			if request.Resume || request.Alias != "/mnt/a" || dirs[request.Path] == 0 || seen[request.Path] {
				t.Fatal("stale cursor or repeated committed work", request)
			}
			seen[request.Path] = true
			samples[i].Direct = 10
		}
		a.complete(samples)
	}
	if root.bytes != int64(64+10*len(dirs)) || root.pending != 0 || root.lane.busy != 0 || a.cycle.rounds != 1 || a.roots["/b"].bytes != 1024 || len(a.files) != 1 {
		t.Fatal("scan did not converge after interruption", root)
	}
}

func TestInterruptedBrowserCursorRestartsWithoutPartialRows(t *testing.T) {
	link := &indexLink{tally: newTally(), aliases: map[mountKey]string{{}: "/mnt/open"}}
	idx := link.browse(mountKey{}, nil)
	a := link.tally
	a.next(time.Now())
	a.complete([]tallySample{{Entries: []diskStat{{Name: ".", Kind: "directory", Bytes: 512}}}})
	idx.reload("")
	a.next(time.Now())
	a.complete([]tallySample{{More: true, Entries: []diskStat{{Name: "stale", Kind: "file", Bytes: 1024}}}})
	previous, changed := idx.version(""), idx.changed
	if !a.next(time.Now())[0].Resume {
		t.Fatal("expected an open browser cursor")
	}
	a.interrupt()
	select {
	case <-changed:
	default:
		t.Fatal("previous session not signalled")
	}
	if idx.version("") == previous || idx.tree.root.total != 512 {
		t.Fatal("stale session or partial listing")
	}
	if req := a.next(time.Now()); len(req) != 1 || req[0].Resume || !req[0].Details {
		t.Fatal(req)
	}
	a.complete([]tallySample{{Entries: []diskStat{{Name: ".", Kind: "directory", Bytes: 4096}}}})
	if idx.tree.root.total != 4096 || idx.tree.root.children["stale"] != nil || idx.pending[""] {
		t.Fatal("partial rows followed a new connection")
	}
}

func TestInterruptedLinkResumesOnlyMatchingPlan(t *testing.T) {
	pool := &workerIndexes{tracking: true}
	cleanup := func() {
		if c := pool.detach(); c != nil {
			c.Close()
		}
		pool.wg.Wait()
	}
	t.Cleanup(cleanup)
	attach := func(session, digest string) (net.Conn, *gob.Decoder) {
		worker, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		peer.SetDeadline(time.Now().Add(4 * time.Second))
		pool.attach(&workspaceSession{Session: session, digest: digest, resources: []diskResource{
			{path: "/data", alias: "/mnt/d"},
		}}, worker)
		return peer, gob.NewDecoder(peer)
	}
	next := func(decoder *gob.Decoder, path string, resume bool) {
		var req []tallyPath
		if err := decoder.Decode(&req); err != nil || len(req) != 1 || req[0].Resume != resume || req[0].Path != path {
			t.Fatal(req, err)
		}
	}
	drop := func(peer net.Conn) {
		t.Helper()
		done := pool.done()
		peer.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("lost helper remained connected")
		}
	}
	peer, decoder := attach("first", "same")
	first := pool.link
	next(decoder, "", false)
	encoder := gob.NewEncoder(peer)
	if err := encoder.Encode([]tallySample{{Direct: 5, Dirs: map[string]uint64{"child": 1}}}); err != nil {
		t.Fatal(err)
	}
	next(decoder, "child", false)
	if err := encoder.Encode([]tallySample{{Direct: 2048, More: true}}); err != nil {
		t.Fatal(err)
	}
	next(decoder, "child", true)
	drop(peer)
	for i := range 3 {
		if c := pool.lostHelper(); c != nil {
			t.Fatal("duplicate disconnect")
		}
		peer, decoder = attach(fmt.Sprint(i), "same")
		if pool.consume(first, []tallySample{{Direct: 500}}) != net.ErrClosed {
			t.Fatal("stale response accepted")
		}
		next(decoder, "child", false)
		if pool.tally != first.tally || pool.tally.roots["/data"].bytes != 5 {
			t.Fatal("restarted an already counted root")
		}
		drop(peer)
	}
	peer, decoder = attach("changed", "other")
	next(decoder, "", false)
	if pool.tally == first.tally || pool.tally.roots["/data"].bytes != 0 {
		t.Fatal("different plan inherited credits")
	}
	drop(peer)
	cleanup()
	if pool.tally != nil || pool.digest != "" {
		t.Fatal("shutdown retained interrupted index")
	}
}

var workspaceLimits = map[int]string{
	128:        "GOMEMLIMIT=80MiB",
	256:        "GOMEMLIMIT=160MiB",
	768:        "GOMEMLIMIT=480MiB",
	1024:       "GOMEMLIMIT=640MiB",
	1536:       "GOMEMLIMIT=960MiB",
	2147483647: "GOMEMLIMIT=1342177279MiB",
}

func checkWorkspaceLimits(t *testing.T, args []string, memoryMiB int) {
	t.Helper()
	memory := slices.Index(args, "--memory")
	limit := slices.Index(args, workspaceLimits[memoryMiB])
	if memory < 0 || memory+1 >= len(args) || args[memory+1] != fmt.Sprintf("%dm", memoryMiB) || limit < 1 || args[limit-1] != "--env" {
		t.Fatalf("wrong limits for %d MiB: %q", memoryMiB, args)
	}
}

func TestWorkspaceMemorySettings(t *testing.T) {
	for mib := range workspaceLimits {
		args, err := (workspacePlan{memoryMiB: mib}).runArgs("worker", "/tmp/worker.sock")
		if err != nil {
			t.Fatal(err)
		}
		checkWorkspaceLimits(t, args, mib)
	}
	p, d := workspacePlatform(t)
	dir := p.api.db.Directory
	for _, invalid := range []string{"", "0", "127", "-1", "1024m", "1024.5", "2147483648"} {
		if err := os.WriteFile(filepath.Join(dir, memoryConfig), []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := workspaceMemory(dir, true); err == nil || !strings.Contains(err.Error(), memoryConfig) {
			t.Fatal("accepted invalid memory limit", invalid, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, memoryConfig), []byte("1024\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.memory = 1024
	p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	if err := os.WriteFile(filepath.Join(dir, memoryConfig), []byte("1536"), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed := p.Expect(200, "POST", workspaceRoute, object{"action": "open"}, nil); changed["changed"] != true {
		t.Fatal("missing plan change")
	}
	d.memory = 1536
	p.Expect(201, "POST", workspaceRoute, object{"action": "sync", "session": d.id}, nil)
}

func checkInterruptedPass(t *testing.T, ctx context.Context, h *Handler, session, root string, ready func() string) {
	t.Helper()
	node := &h.workspaceNode
	limits, err := node.docker(ctx, "container", "inspect", "--format", "{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}}", session)
	if err != nil || strings.TrimSpace(limits) != "805306368 250000000" {
		t.Fatal("wrong collector limits", limits, err)
	}
	for n := range 768 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprint(n)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	recheck := func() {
		if _, _, err := h.recheck(workspaceRequest{Action: "recheck", Session: session}); err != nil {
			t.Fatal(err)
		}
	}
	pool := &node.indexes
	recheck()
	pool.mu.Lock()
	a := pool.tally
	rounds, started := a.cycle.rounds, a.cycle.started
	pool.mu.Unlock()
	for i := range 2 {
		before := waitForFragments(t, ctx, pool, int64(100*(i+1)))
		if _, err := node.docker(ctx, "rm", "-f", session); err != nil {
			t.Fatal(err)
		}
		next := ready()
		if next == session || !pool.connected(next) {
			t.Fatal("worker did not reconnect to a new helper", next)
		}
		session = next
		pool.mu.Lock()
		same := pool.tally == a && a.cycle.started == started && a.cycle.fragments >= before
		pool.mu.Unlock()
		if !same {
			t.Fatal("collector loss discarded the current scan")
		}
	}
	waitForWorkspaceUsage(t, pool, root)
	recheck()
	waitForWorkspaceUsage(t, pool, root)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if a.cycle.rounds != rounds+2 {
		t.Fatal("recovery lost or duplicated a pass", a.cycle)
	}
}

func waitForFragments(t *testing.T, ctx context.Context, pool *workerIndexes, goal int64) int64 {
	t.Helper()
	for {
		pool.mu.Lock()
		a := pool.tally
		count, changed := a.cycle.fragments, a.changed
		pool.mu.Unlock()
		if count >= goal {
			return count
		}
		select {
		case <-ctx.Done():
			t.Fatal("scan stopped progressing", count)
		case <-changed:
		}
	}
}
