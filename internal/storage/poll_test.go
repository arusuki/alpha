package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pollRoots(t *testing.T, a *tallyIndex, samples map[string]tallySample) {
	t.Helper()
	if a.cycle.rounds > 0 {
		a.cycle.started = time.Now().Add(-a.cycle.interval)
	}
	goal := a.cycle.rounds + 1
	seen := map[string]bool{}
	for n := 0; n <= len(samples); n++ {
		paths := a.next(time.Now())
		if len(paths) == 0 || len(paths) > scanSlots || len(a.next(time.Now())) > 0 {
			t.Fatalf("invalid flight %v", paths)
		}
		var out []tallySample
		for _, p := range paths {
			key := filepath.Join(p.Alias, p.Path)
			s, ok := samples[key]
			if !ok || seen[key] {
				t.Fatalf("unexpected or duplicate inspection %s", key)
			}
			seen[key] = true
			out = append(out, s)
		}
		if !a.complete(out) {
			t.Fatal("completion refused")
		}
		if a.cycle.rounds == goal {
			if len(seen) != len(samples) {
				t.Fatal("pass ended too soon", seen)
			}
			return
		}
	}
	t.Fatal("pass never ended")
}

func TestStablePollDoesNotPublishAndRetriesFailures(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/data", alias: "/mnt/d", id: "a"}, {path: "/layer", alias: "/mnt/l", kind: resourceImageLayer}})
	s := map[string]tallySample{"/mnt/d": {Dirs: map[string]uint64{"files": 1}}, "/mnt/d/files": {Direct: 4096}, "/mnt/l": {Issue: scanRead}}
	pollRoots(t, a, s)
	s["/mnt/l"] = tallySample{Direct: 512}
	pollRoots(t, a, s)
	delete(s, "/mnt/l")
	v, ch := a.revision, a.changed
	if a.delay(a.cycle.started) != time.Hour || len(a.next(a.cycle.nextStart().Add(-time.Millisecond))) != 0 {
		t.Fatal("early recheck")
	}
	pollRoots(t, a, s)
	if a.revision != v || a.changed != ch || a.roots["/layer"].bytes != 512 {
		t.Fatal("unchanged poll signaled or lost image")
	}
	root := a.roots["/data"]
	pollRoots(t, a, map[string]tallySample{"/mnt/d": {Issue: scanRead}})
	if root.bytes != 4096 || root.gaps != 1 || a.revision == v {
		t.Fatal("failed read lost last credit")
	}
	s["/mnt/d/files"] = tallySample{Direct: 65536}
	pollRoots(t, a, s)
	if root.bytes != 65536 || root.gaps != 0 || root.pending != 0 {
		t.Fatal("failed to converge", root)
	}
}

func TestRecheckMovesLinksAndDeletedSubtrees(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/a", alias: "/mnt/a", id: "a"}, {path: "/b", alias: "/mnt/b", id: "b"}})
	key := fileKey{1, 17}
	links := map[fileKey]int64{key: 4096}
	s := map[string]tallySample{"/mnt/a": {Direct: 4096}, "/mnt/b": {}}
	pollRoots(t, a, s)
	s["/mnt/a"] = tallySample{Links: links}
	s["/mnt/b"] = tallySample{Links: links}
	pollRoots(t, a, s)
	v := a.revision
	pollRoots(t, a, s)
	if len(a.files[key].names) != 2 || a.revision != v || a.roots["/a"].bytes+a.roots["/b"].bytes != 4096 {
		t.Fatal("link credit unstable")
	}
	s["/mnt/b"] = tallySample{}
	pollRoots(t, a, s)
	if a.revision == v || len(a.files[key].names) != 1 {
		t.Fatal("ownership-only change missed")
	}
	s["/mnt/a"] = tallySample{Dirs: map[string]uint64{"deep": 2}}
	s["/mnt/a/deep"] = tallySample{Direct: 32768}
	pollRoots(t, a, s)
	delete(s, "/mnt/a/deep")
	s["/mnt/a"] = tallySample{}
	s["/mnt/b"] = tallySample{Dirs: map[string]uint64{"moved": 2}}
	s["/mnt/b/moved"] = tallySample{Direct: 32768}
	pollRoots(t, a, s)
	if len(a.files) != 0 || a.roots["/a"].bytes != 0 || a.roots["/b"].bytes != 32768 {
		t.Fatal("stale moved subtree")
	}
}

func TestWideCursorsYieldToInteractiveAndFreshWork(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{path: "/data", alias: "/mnt/d", id: "a"}})
	now := time.Now()
	a.next(now)
	dirs := map[string]uint64{}
	for i := range scanSlots + 1 {
		dirs[string(rune('a'+i))] = uint64(i + 1)
	}
	a.complete([]tallySample{{Dirs: dirs}})
	first := a.next(now)
	if len(first) != scanSlots {
		t.Fatal(first)
	}
	out := make([]tallySample, scanSlots)
	for i := range out {
		out[i] = tallySample{More: true, Direct: 1}
	}
	a.complete(out)
	if a.roots["/data"].bytes != 0 {
		t.Fatal("partial published")
	}
	link := indexLink{tally: a, aliases: map[mountKey]string{{}: "/mnt/open"}}
	link.browse(mountKey{}, nil)
	fresh, page := false, false
	for step := 0; step < 4; step++ {
		req := a.next(now)
		if len(req) > scanSlots {
			t.Fatal("budget exceeded")
		}
		samples := make([]tallySample, len(req))
		for i, p := range req {
			if p.Details {
				page = true
				continue
			}
			if !p.Resume {
				fresh = true
			}
			samples[i].Direct = 10
		}
		if len(req) == 0 {
			break
		}
		if step == 0 && (!fresh || !page) {
			t.Fatal("wide cursors starved interactive or fresh work")
		}
		a.complete(samples)
	}
	if a.roots["/data"].bytes != 11*scanSlots+10 || a.cycle.rounds != 1 {
		t.Fatal("lost cursor", a.roots["/data"])
	}
}

func TestPollSettingsAndEstimate(t *testing.T) {
	p, d := workspacePlatform(t)
	q := object{"action": "open"}
	p.Expect(201, "POST", workspaceRoute, q, nil)
	change := object{"action": "poll", "session": d.id}
	for _, minutes := range []int{-1, 0, 1, 6, 241} {
		change["interval_minutes"] = minutes
		p.Expect(400, "POST", workspaceRoute, change, nil)
	}
	change["interval_minutes"] = 30
	change["refresh"] = true
	p.Expect(400, "POST", workspaceRoute, change, nil)
	delete(change, "refresh")
	change["session"] = "stale"
	p.Expect(409, "POST", workspaceRoute, change, nil)
	change["session"] = d.id
	result := p.Expect(200, "POST", workspaceRoute, change, nil)
	if result["interval_minutes"] != float64(30) {
		t.Fatal(result)
	}
	var count int
	if err := p.api.db.SQL.QueryRow("SELECT count(*) FROM audit WHERE actor='administrator' AND action='storage.poll.applied' AND detail='interval_minutes=30'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if info, err := os.Stat(filepath.Join(p.api.db.Directory, pollConfig)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	interval, e := readPollInterval(p.api.db.Directory)
	if e != nil || interval != 30*time.Minute {
		t.Fatal(interval, e)
	}
	if e = os.WriteFile(filepath.Join(p.api.db.Directory, pollConfig), []byte("broken"), 0o600); e != nil {
		t.Fatal(e)
	}
	if _, e = readPollInterval(p.api.db.Directory); e == nil {
		t.Fatal("bad configuration silently accepted")
	}
	now := time.Now()
	c := pollCycle{interval: defaultPoll}
	c.begin(now)
	if c.status(now).EstimatedFinish != 0 {
		t.Fatal("unmeasured ETA")
	}
	c.fragments = 1000
	c.finish(now.Add(80 * time.Second))
	if c.status(now).EstimatedFinish != now.Unix()+3680 {
		t.Fatal("next pass estimate")
	}
	if c.status(now.Add(2*time.Hour)).EstimatedFinish != now.Unix()+7280 {
		t.Fatal("overdue estimate lies in the past")
	}
	c.begin(now)
	c.fragments = 500
	if c.status(now.Add(time.Minute)).EstimatedFinish != now.Unix()+120 {
		t.Fatal("in-progress estimate")
	}
}

func TestVisibleSubscriptionsAndManualRecheck(t *testing.T) {
	a := newTally()
	link := indexLink{tally: a, aliases: map[mountKey]string{{}: "/mnt/open"}}
	idx := link.browse(mountKey{}, nil)
	a.next(time.Now())
	a.complete([]tallySample{{Entries: []diskStat{{Name: ".", Kind: "directory", Bytes: 512}}}})
	j := idx.pages[""]
	if j.due.Sub(j.checked) != idleDelay {
		t.Fatal("unviewed should be slow")
	}
	x, y := idx.subscribe(""), idx.subscribe("")
	idx.unsubscribe(x)
	if j.due.Sub(j.checked) != visibleDelay {
		t.Fatal("second reader lost priority")
	}
	idx.unsubscribe(y)
	if j.due.Sub(j.checked) != idleDelay {
		t.Fatal("failed to slow down")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if idx.wait(ctx, "", idx.version("")) || j.readers != 0 {
		t.Fatal("reader leaked")
	}
	idx.reload("")
	idx.reload("")
	if len(idx.queue) != 1 || len(a.next(time.Now())) != 1 {
		t.Fatal("refresh not coalesced")
	}
	a.complete([]tallySample{{Entries: []diskStat{{Name: ".", Kind: "directory", Bytes: 1024}}}})
	if idx.tree.root.total != 1024 || idx.pending[""] {
		t.Fatal("refresh did not publish")
	}
	a.next(j.due)
	a.complete([]tallySample{{More: true, Entries: []diskStat{{Name: ".", Kind: "directory", Bytes: 2048}}}})
	idx.reload("")
	a.next(time.Now())
	a.complete([]tallySample{{}})
	if !idx.pending[""] || idx.tree.root.total != 1024 {
		t.Fatal("manual request accepted stale in-flight data")
	}
	if req := a.next(time.Now()); len(req) != 1 || req[0].Resume {
		t.Fatal(req)
	}
	a.complete([]tallySample{{Entries: []diskStat{{Name: ".", Kind: "directory", Bytes: 4096}}}})
	if idx.tree.root.total != 4096 || idx.pending[""] {
		t.Fatal("manual retry missing")
	}
}

func TestRoundRobinAndOverrun(t *testing.T) {
	a := newTally()
	a.start([]diskResource{{id: "1", path: "/hot", alias: "/mnt/a"}, {id: "2", path: "/cold", alias: "/mnt/b"}})
	now := time.Now()
	if len(a.next(now)) != 2 {
		t.Fatal("roots must share a turn")
	}
	first := []tallySample{{Dirs: map[string]uint64{}}, {Dirs: map[string]uint64{"only": 1}}}
	for i := range 50 {
		first[0].Dirs[string(rune(65+i))] = uint64(i + 1)
	}
	a.complete(first)
	req := a.next(now.Add(2 * time.Hour))
	if len(req) != scanSlots || req[1].Alias != "/mnt/b" || req[1].Path != "only" {
		t.Fatal("starved root or overlapping scan", req)
	}
	for len(req) > 0 {
		a.complete(make([]tallySample, len(req)))
		req = a.next(time.Now())
	}
	if a.cycle.rounds != 1 {
		t.Fatal("never finished", a.cycle)
	}
	a.cycle.started = now.Add(-2 * time.Hour)
	if a.delay(time.Now()) != scanPause || len(a.next(time.Now())) != 2 {
		t.Fatal("missed overdue pass")
	}
}

func TestPollPermissionAndRequestBoundaries(t *testing.T) {
	p, d := workspacePlatform(t)
	p.Expect(201, "POST", workspaceRoute, object{"action": "open"}, nil)
	for _, key := range []string{"after", "expand"} {
		q := object{"action": "list", "container": d.ids[0], "session": d.id, "refresh": true, key: true}
		if key == "after" {
			q[key] = "123"
		}
		p.Expect(400, "POST", workspaceRoute, q, nil)
	}
	p.Expect(400, "POST", workspaceRoute, object{"action": "recheck", "session": d.id, "path": "a"}, nil)
	p.Expect(400, "POST", workspaceRoute, object{"action": "usage", "session": d.id, "refresh": true}, nil)
	p.Expect(201, "POST", "/api/users", object{"username": "reader", "password": "Reader-password-123", "role": "viewer"}, nil)
	p.Login(false, "reader", "Reader-password-123")
	p.Expect(403, "POST", workspaceRoute, object{"action": "poll", "session": d.id, "interval_minutes": 5}, nil)
	p.Expect(403, "POST", workspaceRoute, object{"action": "recheck", "session": d.id}, nil)
}

func TestShortPauseOnlyForLightBackgroundBatches(t *testing.T) {
	batch := make([]tallySample, scanSlots)
	for i := range batch {
		batch[i].Seen = scanNames / scanSlots
	}
	if batchPause(time.Millisecond, batch) != lightPause || batchPause(lightPause, batch) != scanPause {
		t.Fatal("slow batches must keep the normal pause")
	}
	for _, heavy := range []tallySample{{Seen: scanNames}, {Issue: scanRead}, {More: true}, {Entries: []diskStat{{Name: "."}}}} {
		batch[0] = heavy
		if batchPause(time.Millisecond, batch) != scanPause {
			t.Fatal("reduced pause for busy batch", heavy)
		}
	}
}

func TestPollDisconnectedAfterSave(t *testing.T) {
	p, _ := workspacePlatform(t)
	q := workspaceRequest{Action: "poll", Session: "gone", Interval: 30}
	if err := os.WriteFile(filepath.Join(p.api.db.Directory, pollConfig), []byte("30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := p.api.applySavedPoll("alice", q)
	if err == nil || !strings.Contains(err.Error(), "已保存，应用失败") {
		t.Fatal(err)
	}
	var actor, action, detail string
	err = p.api.db.SQL.QueryRow("SELECT actor,action,detail FROM audit WHERE action LIKE 'storage.poll.%'").Scan(&actor, &action, &detail)
	if err != nil || actor != "alice" || action != "storage.poll.pending" || detail != "interval_minutes=30" {
		t.Fatal(actor, action, detail, err)
	}
}
