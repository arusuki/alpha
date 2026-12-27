package process

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
)

// fakeRound is what one stream "delivery" carries: some events, then either an
// error that ends the stream or nothing, which keeps it open.
type fakeRound struct {
	events []*tetragon.GetEventsResponse
	err    error
}

// fakeSource is a controllable Source. Bootstrap replays one configured listing
// per call and repeats the last one, so a reconnect or a reconciliation is
// observable; with no listings at all it behaves like a source that cannot
// enumerate processes.
type fakeSource struct {
	mu             sync.Mutex
	listings       [][]*tetragon.Process
	bootstrapN     int
	delivered      int
	subscribed     bool
	active         int
	closed         int
	earlyBootstrap bool
	rounds         chan fakeRound
	gate           chan struct{}
	failure        error
}

func newFakeSource(listings ...[]*tetragon.Process) *fakeSource {
	return &fakeSource{listings: listings, rounds: make(chan fakeRound, 64)}
}

// setGate makes the next Bootstrap call block until the returned channel is
// closed, which is how a test holds the cold-start window open.
func (f *fakeSource) setGate(gate chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gate = gate
}

// setListing replaces the process cache every later Bootstrap call reports.
func (f *fakeSource) setListing(processes ...*tetragon.Process) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listings = [][]*tetragon.Process{processes}
}

func (f *fakeSource) setBootstrapError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failure = err
}

func (f *fakeSource) Bootstrap(ctx context.Context) ([]*tetragon.Process, error) {
	f.mu.Lock()
	if !f.subscribed {
		f.earlyBootstrap = true
	}
	if f.listings == nil {
		f.mu.Unlock()
		return nil, ErrNoBootstrap
	}
	index := f.bootstrapN
	f.bootstrapN++
	if index >= len(f.listings) {
		index = len(f.listings) - 1
	}
	listing, gate, failure := f.listings[index], f.gate, f.failure
	f.gate = nil // only the next call waits
	f.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if failure != nil {
		return nil, failure
	}
	return listing, nil
}

func (f *fakeSource) bootstrapCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bootstrapN
}

func (f *fakeSource) deliveredCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.delivered
}

func (f *fakeSource) Subscribe(ctx context.Context) (<-chan StreamEvent, error) {
	f.mu.Lock()
	f.subscribed = true
	f.active++
	f.mu.Unlock()
	events := make(chan StreamEvent, eventBuffer)
	go func() {
		defer func() {
			f.mu.Lock()
			f.active--
			f.mu.Unlock()
			close(events)
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case round := <-f.rounds:
				for _, event := range round.events {
					select {
					case <-ctx.Done():
						return
					case events <- StreamEvent{Response: event}:
					}
					f.mu.Lock()
					f.delivered++
					f.mu.Unlock()
				}
				if round.err != nil {
					select {
					case events <- StreamEvent{Err: round.err}:
					case <-ctx.Done():
					}
					return
				}
			}
		}
	}()
	return events, nil
}

func (f *fakeSource) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func containerOf(forest *Forest, id string) *Container {
	for _, container := range forest.Containers {
		if container.ID == id {
			return container
		}
	}
	return nil
}

func execIDs(container *Container) map[string]bool {
	ids := map[string]bool{}
	if container == nil {
		return ids
	}
	var walk func([]*Process)
	walk = func(nodes []*Process) {
		for _, n := range nodes {
			ids[n.ExecID] = true
			walk(n.Children)
		}
	}
	walk(container.Roots)
	return ids
}

// cachedProc builds a process that a process-cache dump would report. Its start
// time is far in the past, so it is old enough to be counted as a ghost. The PID
// is derived from the name, because two live processes on one host cannot share
// a PID and reconciliation reads a shared PID as a superseded exec image.
func cachedProc(execID string) *tetragon.Process {
	var pid uint32
	for i := 0; i < len(execID); i++ {
		pid = pid*31 + uint32(execID[i])
	}
	return proc(execID, "", "/bin/"+execID, "", "abc123", pid, 0)
}

// Starting the watcher must build the tree immediately from the process cache,
// before any event arrives.
func TestWatcherBuildsTreeOnStart(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{
		proc("parent", "", "/bin/bash", "-l", "abc123", 100, 0),
		proc("child", "parent", "/bin/sh", "-c sleep 10", "abc123", 200, time.Second),
	})
	watcher := NewWatcher(context.Background(), src)
	defer watcher.Close()

	waitFor(t, "bootstrapped forest", func() bool {
		forest, status := watcher.Snapshot(false)
		return status.Bootstrapped && status.Connected && containerOf(forest, "abc123") != nil
	})
	forest, status := watcher.Snapshot(false)
	container := containerOf(forest, "abc123")
	if container.ProcessCount != 2 {
		t.Fatalf("process count = %d, want 2", container.ProcessCount)
	}
	if len(container.Roots) != 1 || container.Roots[0].ExecID != "parent" {
		t.Fatalf("roots = %+v, want a single parent root", container.Roots)
	}
	if !status.Since.Before(time.Now().Add(time.Second)) {
		t.Fatalf("status = %+v, want a start time in the past", status)
	}
}

// Subscribing happens before the process cache is dumped, so an event that
// arrives in that window must still reach the tree instead of being lost.
func TestWatcherBuffersEventsDuringBootstrap(t *testing.T) {
	gate := make(chan struct{})
	src := newFakeSource([]*tetragon.Process{cachedProc("dump")})
	src.setGate(gate)
	watcher := newWatcher(context.Background(), src, time.Hour, nil)
	defer watcher.Close()

	waitFor(t, "the process cache dump to start", func() bool { return src.bootstrapCalls() >= 1 })
	window := proc("window", "", "/bin/window", "", "abc123", 200, 0)
	src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{execEvent(window)}}
	waitFor(t, "the event to arrive while the dump is held open", func() bool { return src.deliveredCount() >= 1 })
	close(gate)

	waitFor(t, "the dump plus the buffered event", func() bool {
		forest, _ := watcher.Snapshot(false)
		ids := execIDs(containerOf(forest, "abc123"))
		return ids["dump"] && ids["window"]
	})
}

// Live events must keep updating the in-memory tree after the initial build.
func TestWatcherAppliesLiveEvents(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{})
	watcher := NewWatcher(context.Background(), src)
	defer watcher.Close()

	waitFor(t, "an observed empty cache", func() bool {
		forest, status := watcher.Snapshot(false)
		return status.Bootstrapped && !status.LastObservedAt.IsZero() && len(forest.Containers) == 0
	})
	_, initial := watcher.Snapshot(false)
	parent := proc("parent", "", "/bin/bash", "", "abc123", 100, 0)
	child := proc("child", "parent", "/bin/sh", "-c run", "abc123", 200, time.Second)
	src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{execEvent(parent), execEvent(child)}}
	waitFor(t, "two live processes", func() bool {
		forest, _ := watcher.Snapshot(false)
		container := containerOf(forest, "abc123")
		return container != nil && container.ProcessCount == 2
	})

	_, running := watcher.Snapshot(false)
	if !running.LastObservedAt.After(initial.LastObservedAt) {
		t.Fatal("exec did not advance observation time")
	}
	src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{exitEvent(parent)}}
	waitFor(t, "the parent exit to splice its child", func() bool {
		forest, _ := watcher.Snapshot(false)
		container := containerOf(forest, "abc123")
		return container != nil && container.ProcessCount == 1 &&
			len(container.Roots) == 1 && container.Roots[0].ExecID == "child"
	})
	_, exited := watcher.Snapshot(false)
	if !exited.LastObservedAt.After(running.LastObservedAt) {
		t.Fatal("exit did not advance observation time")
	}
}

// A broken stream must reconnect and rebuild from a fresh listing rather than
// carry on with the stale tree.
func TestWatcherReconnectsAndRebuildsTree(t *testing.T) {
	src := newFakeSource(
		[]*tetragon.Process{proc("old", "", "/bin/old", "gone", "abc123", 10, 0)},
		[]*tetragon.Process{proc("new", "", "/bin/new", "here", "abc123", 20, time.Second)},
	)
	watcher := NewWatcher(context.Background(), src)
	defer watcher.Close()

	waitFor(t, "the first listing", func() bool {
		forest, _ := watcher.Snapshot(false)
		container := containerOf(forest, "abc123")
		return container != nil && len(container.Roots) == 1 && container.Roots[0].ExecID == "old"
	})

	src.rounds <- fakeRound{err: errors.New("tetragon socket closed")}
	waitFor(t, "a reconnect that re-lists the process cache", func() bool {
		forest, status := watcher.Snapshot(false)
		if status.Reconnects < 1 || src.bootstrapCalls() < 2 {
			return false
		}
		container := containerOf(forest, "abc123")
		return container != nil && len(container.Roots) == 1 && container.Roots[0].ExecID == "new"
	})
}

// A process the cache knows but the event stream never delivered must be
// restored by reconciliation, which is the only recovery path for events the
// agent itself dropped.
func TestWatcherAlignmentAddsMissedProcesses(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{cachedProc("a")})
	watcher := newWatcher(context.Background(), src, time.Hour, nil)
	defer watcher.Close()
	waitFor(t, "the initial forest", func() bool {
		forest, _ := watcher.Snapshot(false)
		return execIDs(containerOf(forest, "abc123"))["a"]
	})

	src.setListing(cachedProc("a"), cachedProc("b"))
	watcher.reconcile(context.Background())

	forest, status := watcher.Snapshot(false)
	ids := execIDs(containerOf(forest, "abc123"))
	if !ids["a"] || !ids["b"] {
		t.Fatalf("exec ids = %v, want the missed process restored", ids)
	}
	if status.Alignment == nil {
		t.Fatal("alignment was not recorded")
	}
	if status.Alignment.Added != 1 || status.Alignment.Matched != 1 || status.Alignment.Ghosts != 0 {
		t.Fatalf("alignment = %+v, want 1 added and 1 matched, no ghosts", status.Alignment)
	}
	if status.Alignment.Percent != 50 {
		t.Fatalf("percent = %v, want 50", status.Alignment.Percent)
	}
}

// A process whose exit event was lost shows up as a ghost and is dropped only
// once the cache omits it twice, so one lagging dump cannot remove it.
func TestWatcherAlignmentDropsRepeatedGhosts(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{cachedProc("a"), cachedProc("b")})
	watcher := newWatcher(context.Background(), src, time.Hour, nil)
	defer watcher.Close()
	waitFor(t, "both processes", func() bool {
		forest, _ := watcher.Snapshot(false)
		return len(execIDs(containerOf(forest, "abc123"))) == 2
	})

	src.setListing(cachedProc("a"))
	watcher.reconcile(context.Background())

	forest, status := watcher.Snapshot(false)
	if ids := execIDs(containerOf(forest, "abc123")); !ids["a"] || !ids["b"] {
		t.Fatalf("exec ids = %v, want the first miss to keep the process", ids)
	}
	if status.Alignment.Ghosts != 1 || status.Alignment.Removed != 0 || status.Alignment.Matched != 1 {
		t.Fatalf("alignment = %+v, want one ghost pending removal and one match", status.Alignment)
	}
	if status.Alignment.Percent != 50 {
		t.Fatalf("percent = %v, want 50", status.Alignment.Percent)
	}

	watcher.reconcile(context.Background())
	forest, status = watcher.Snapshot(false)
	if ids := execIDs(containerOf(forest, "abc123")); !ids["a"] || ids["b"] {
		t.Fatalf("exec ids = %v, want the repeated ghost dropped", ids)
	}
	if status.Alignment.Removed != 1 || status.Alignment.Ghosts != 0 {
		t.Fatalf("alignment = %+v, want one removal", status.Alignment)
	}
	if status.Alignment.Percent != 100 {
		t.Fatalf("percent = %v, want 100 once both agree", status.Alignment.Percent)
	}
}

// The agent's process cache is capacity-bounded and evicts running processes.
// Such a process is missing from every later dump, so without the probe the
// reconciliation would delete a process that is still running, for good. It
// must survive, and the eviction must be reported so an undersized agent cache
// is visible rather than silent.
func TestWatcherAlignmentKeepsEvictedProcess(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{cachedProc("a"), cachedProc("b")})
	prober := fakeProber(func(uint32, time.Time) bool { return true })
	watcher := newWatcher(context.Background(), src, time.Hour, prober)
	defer watcher.Close()
	waitFor(t, "both processes", func() bool {
		forest, _ := watcher.Snapshot(false)
		return len(execIDs(containerOf(forest, "abc123"))) == 2
	})

	// The cache now omits "b", which was evicted rather than exited.
	src.setListing(cachedProc("a"))
	watcher.reconcile(context.Background())
	watcher.reconcile(context.Background())

	forest, status := watcher.Snapshot(false)
	if ids := execIDs(containerOf(forest, "abc123")); !ids["a"] || !ids["b"] {
		t.Fatalf("exec ids = %v, want the evicted process kept", ids)
	}
	if status.Alignment.Evicted != 1 || status.Alignment.Removed != 0 || status.Alignment.Matched != 1 {
		t.Fatalf("alignment = %+v, want one eviction and one match, no removal", status.Alignment)
	}
	if status.Alignment.Percent != 50 {
		t.Fatalf("percent = %v, want 50 while the cache lags the forest", status.Alignment.Percent)
	}
}

// The resident watcher must probe liveness by default, or the eviction fix
// would be wired up nowhere outside the tests.
func TestNewWatcherProbesLivenessByDefault(t *testing.T) {
	watcher := NewWatcher(context.Background(), newFakeSource([]*tetragon.Process{}))
	defer watcher.Close()
	if _, ok := watcher.prober.(*ProcProber); !ok {
		t.Fatalf("prober = %T, want *ProcProber", watcher.prober)
	}
}

// A failed reconciliation is recorded but must not disturb collection.
func TestWatcherAlignmentFailureIsNotFatal(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{cachedProc("a")})
	watcher := newWatcher(context.Background(), src, time.Hour, nil)
	defer watcher.Close()
	waitFor(t, "the initial forest", func() bool {
		forest, _ := watcher.Snapshot(false)
		return execIDs(containerOf(forest, "abc123"))["a"]
	})

	_, before := watcher.Snapshot(false)
	src.setBootstrapError(errors.New("tetragon unreachable"))
	watcher.reconcile(context.Background())

	_, status := watcher.Snapshot(false)
	if status.Alignment == nil || status.Alignment.Error == "" {
		t.Fatalf("alignment = %+v, want the failure recorded", status.Alignment)
	}
	if !status.Connected || !status.LastObservedAt.Equal(before.LastObservedAt) {
		t.Fatal("a failed alignment changed connection or observation time", status)
	}
	src.setBootstrapError(nil)
	watcher.reconcile(t.Context())
	_, status = watcher.Snapshot(false)
	if !status.LastObservedAt.After(before.LastObservedAt) || !status.LastObservedAt.Equal(status.Alignment.At) {
		t.Fatal("a successful alignment did not update the observation time", status)
	}
}

// A source that cannot enumerate processes has nothing to align against, so it
// must not be reported as a reconciliation failure.
func TestWatcherAlignmentSkipsSourcesWithoutCache(t *testing.T) {
	src := newFakeSource()
	watcher := newWatcher(context.Background(), src, time.Hour, nil)
	defer watcher.Close()

	watcher.reconcile(context.Background())
	if _, status := watcher.Snapshot(false); status.Alignment != nil {
		t.Fatalf("alignment = %+v, want none without a process cache", status.Alignment)
	}
}

// Readers snapshot while the stream applies events and reconciliation rewrites
// the status; run under -race to prove the watcher's lock covers both.
func TestWatcherSnapshotIsRaceFree(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{cachedProc("boot")})
	watcher := newWatcher(context.Background(), src, 5*time.Millisecond, nil)
	defer watcher.Close()

	var producers sync.WaitGroup
	producers.Add(1)
	go func() {
		defer producers.Done()
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("proc-%d", i)
			src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{
				execEvent(proc(id, "", "/bin/sh", "-c run", "abc123", uint32(i+2), time.Duration(i)*time.Millisecond)),
			}}
		}
	}()
	for i := 0; i < 300; i++ {
		watcher.Snapshot(i%2 == 0)
	}
	producers.Wait()
}

// The resident path must rebuild exactly the forest the offline replay test
// asserts, so the two entry points cannot drift apart.
func TestWatcherMatchesReplayFixture(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{})
	src.rounds <- fakeRound{events: loadFixtureEvents(t, "../../tests/fixtures/tetragon-events.jsonl")}
	watcher := NewWatcher(context.Background(), src)
	defer watcher.Close()

	waitFor(t, "the fixture forest", func() bool {
		forest, _ := watcher.Snapshot(true)
		totals := map[string]int{}
		for _, container := range forest.Containers {
			totals[container.ID] = container.ProcessCount
		}
		return len(forest.Containers) == 2 && totals["3f2a9c8b1d4e"] == 3 && totals["b7c1e0f2a9d3"] == 2 &&
			forest.Host != nil && forest.Host.ProcessCount == 2
	})
}

func loadFixtureEvents(t *testing.T, path string) []*tetragon.GetEventsResponse {
	t.Helper()
	records, err := readEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	var events []*tetragon.GetEventsResponse
	for _, record := range records {
		event, err := decodeEvent(record)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	return events
}

func dispatch(handler *Handler, method, target string) (int, any, error) {
	return handler.Dispatch(httptest.NewRecorder(), httptest.NewRequest(method, target, nil), platform.User{Role: "viewer"})
}

// Without a Tetragon agent the route reports the feature as unavailable rather
// than serving an empty forest, and unknown paths or methods stay 404.
func TestProcessHandlerUnavailableWithoutWatcher(t *testing.T) {
	handler := NewHandler(nil, testEndpoint)
	for _, target := range []string{"/api/process/forest", "/api/process/unknown"} {
		_, _, err := dispatch(handler, "GET", target)
		var apiError *httpapi.Error
		want := 503
		if target == "/api/process/unknown" {
			want = 404
		}
		if !errors.As(err, &apiError) || apiError.Status != want {
			t.Fatalf("%s err = %v, want status %d", target, err, want)
		}
	}
	if _, _, err := dispatch(handler, "POST", "/api/process/forest"); err == nil {
		t.Fatal("expected a non-GET request to be rejected")
	}
}

func TestProcessHandlerServesForest(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{proc("init", "", "/sbin/init", "", "abc123", 1, 0)})
	watcher := NewWatcher(context.Background(), src)
	defer watcher.Close()
	waitFor(t, "a bootstrapped forest", func() bool {
		_, status := watcher.Snapshot(false)
		return status.Bootstrapped
	})

	handler := NewHandler(watcher, testEndpoint)
	handler.names.read = func(context.Context, string) (map[string]string, error) {
		return map[string]string{"abc123": "test-container"}, nil
	}
	status, value, err := dispatch(handler, "GET", "/api/process/forest")
	if err != nil || status != 200 {
		t.Fatalf("status = %d, err = %v; want 200", status, err)
	}
	body, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value = %T, want a map", value)
	}
	forest, ok := body["forest"].(*Forest)
	if !ok || len(forest.Containers) != 1 || forest.Containers[0].ProcessCount != 1 {
		t.Fatalf("forest = %+v, want one container with one process", body["forest"])
	}
	if forest.Containers[0].Name != "test-container" {
		t.Fatal("handler did not resolve container name")
	}
	if _, ok := body["status"].(Status); !ok {
		t.Fatalf("status = %T, want a process.Status", body["status"])
	}
}

func TestWatcherDrainsBufferedEventsBeforeDisconnect(t *testing.T) {
	gate := make(chan struct{})
	old := cachedProc("old")
	src := newFakeSource([]*tetragon.Process{old})
	src.setGate(gate)
	broken := errors.New("connection ended")
	src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{
		execEvent(cachedProc("first")), exitEvent(old), execEvent(cachedProc("last")),
	}, err: broken}
	watcher := newWatcher(context.Background(), src, time.Hour, nil)
	defer watcher.Close()
	waitFor(t, "stream to end during bootstrap", func() bool {
		src.mu.Lock()
		defer src.mu.Unlock()
		return src.bootstrapN == 1 && src.delivered == 3 && src.active == 0
	})
	close(gate)
	waitFor(t, "disconnect", func() bool {
		_, status := watcher.Snapshot(false)
		return status.Reconnects == 1
	})
	forest, status := watcher.Snapshot(false)
	ids := execIDs(containerOf(forest, "abc123"))
	if status.Connected || status.Error != broken.Error() || !ids["first"] || !ids["last"] || ids["old"] {
		t.Fatalf("status=%+v, live=%v", status, ids)
	}
}

func TestWatcherCancellationJoinsFullSubscription(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{})
	src.setGate(make(chan struct{}))
	events := make([]*tetragon.GetEventsResponse, eventBuffer+1)
	event := execEvent(cachedProc("waiting"))
	for i := range events {
		events[i] = event
	}
	src.rounds <- fakeRound{events: events}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watcher := newWatcher(ctx, src, time.Hour, nil)
	waitFor(t, "full subscription during cache dump", func() bool {
		return src.bootstrapCalls() == 1 && src.deliveredCount() == eventBuffer
	})
	cancel()
	select {
	case <-watcher.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not stop with a full queue")
	}
	watcher.Close()
	watcher.Close()
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.earlyBootstrap || src.active != 0 || src.closed != 1 {
		t.Fatalf("bootstrap before subscription=%v, active=%d, closes=%d", src.earlyBootstrap, src.active, src.closed)
	}
}

func TestCollectRetainsEventsOnCacheAndStreamFailures(t *testing.T) {
	src := newFakeSource([]*tetragon.Process{})
	defer src.Close()
	cacheErr := errors.New("cache unavailable")
	src.setBootstrapError(cacheErr)
	broken := errors.New("connection ended")
	old := cachedProc("old")
	src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{
		execEvent(old), exitEvent(old), execEvent(cachedProc("live")),
	}, err: broken}
	b := NewBuilder()
	stats, err := Collect(t.Context(), src, b)
	if !errors.Is(err, broken) || !errors.Is(stats.BootstrapError, cacheErr) || stats.Exec != 2 || stats.Exit != 1 {
		t.Fatal(stats, err)
	}
	ids := execIDs(containerOf(b.Snapshot(Options{}), "abc123"))
	if !ids["live"] || ids["old"] || src.earlyBootstrap {
		t.Fatalf("live=%v, bootstrap before subscription=%v", ids, src.earlyBootstrap)
	}
}

func TestWatcherBootstrapTimeoutsKeepStreamAndTree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newFakeSource([]*tetragon.Process{cachedProc("cache")})
		src.setGate(make(chan struct{}))
		watcher := newWatcher(t.Context(), src, time.Minute, nil)
		defer watcher.Close()
		synctest.Wait()
		src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{execEvent(cachedProc("live"))}}
		time.Sleep(bootstrapTimeout)
		synctest.Wait()
		forest, status := watcher.Snapshot(false)
		if status.Bootstrapped || status.Error == "" || !execIDs(containerOf(forest, "abc123"))["live"] {
			t.Fatalf("blocked initial cache dump: %+v", status)
		}
		src.setGate(make(chan struct{}))
		time.Sleep(time.Minute)
		synctest.Wait()
		src.rounds <- fakeRound{events: []*tetragon.GetEventsResponse{execEvent(cachedProc("later"))}}
		time.Sleep(bootstrapTimeout)
		synctest.Wait()
		forest, status = watcher.Snapshot(false)
		ids := execIDs(containerOf(forest, "abc123"))
		if src.bootstrapCalls() != 2 || status.Reconnects != 0 || status.Alignment == nil || status.Alignment.Error == "" || !ids["live"] || !ids["later"] || ids["cache"] {
			t.Fatalf("blocked reconciliation: %+v, live=%v", status, ids)
		}
	})
}
