package rootless

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testEventStream struct {
	filters map[string][]string
	send    chan string
	drop    chan struct{}
	done    chan struct{}
}

func eventServer(t *testing.T, socket string) chan *testEventStream {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	streams := make(chan *testEventStream, 4)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stream := &testEventStream{send: make(chan string), drop: make(chan struct{}), done: make(chan struct{})}
		defer close(stream.done)
		if r.URL.Path != "/events" || r.URL.Query().Get("since") != "" || json.Unmarshal([]byte(r.URL.Query().Get("filters")), &stream.filters) != nil {
			t.Error("invalid event subscription", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		streams <- stream
		for {
			select {
			case <-r.Context().Done():
				return
			case <-stream.drop:
				return
			case event := <-stream.send:
				fmt.Fprintln(w, event)
				w.(http.Flusher).Flush()
			}
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return streams
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event stream")
		var zero T
		return zero
	}
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("event stream did not reach expected state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEventStreamsOwnRecoveryAndStopWithLastBinding(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "rootless-events-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	m, u := testManager(t)
	u.Home = dir
	if err = os.MkdirAll(layout(u).Run, 0o700); err != nil {
		t.Fatal(err)
	}
	rootlessStreams := eventServer(t, layout(u).Socket)
	host := "unix://" + dir + "/host.sock"
	hostStreams := eventServer(t, dir+"/host.sock")
	business := dir + "/audit.sock"
	socketFile(t, business)
	source, err := socketIdentity(business)
	if err != nil {
		t.Fatal(err)
	}
	var inspections atomic.Int32
	m.run = func(args, _ []string, _ time.Duration, _ bool) (result, error) {
		switch {
		case strings.Contains(strings.Join(args, " "), "container ls"):
			return result{Out: "target\n"}, nil
		case strings.Contains(strings.Join(args, " "), "container inspect"):
			inspections.Add(1)
			return result{Out: `[{"Id":"target","State":{"Running":false}}]`}, nil
		default:
			return result{}, errors.New("unexpected CLI call")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := newDaemon(ctx, &mountJournal{
		manager: m, user: u, sourceSocket: business, bootID: "boot", stateFile: dir + "/bindings.json",
		store: bindingStore{Version: 1, Bindings: []binding{{
			Host: host, Container: "target", Name: "target", SocketPath: "/sock",
			BootID: "boot", PID: 42, StartedAt: "first", Receipt: &mountReceipt{Namespace: 1, Device: uint64(source.Dev), Inode: source.Ino, MountID: "2"},
		}}},
	})
	t.Cleanup(func() {
		cancel()
		d.wg.Wait()
	})
	d.start()
	rootless := receive(t, rootlessStreams)
	target := receive(t, hostStreams)
	if fmt.Sprint(rootless.filters["type"]) != "[daemon]" || fmt.Sprint(target.filters["event"]) != "[start unpause die destroy]" {
		t.Fatal("subscriptions include unnecessary events", rootless.filters, target.filters)
	}
	eventually(t, func() bool {
		return d.current.Load().Bindings[0].Error != ""
	})
	if inspections.Load() != 1 {
		t.Fatal("duplicate initial reconciliation", inspections.Load())
	}
	before, err := os.Stat(d.journal.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	// Queue an unrelated event followed by a matching one as a processing
	// barrier. Neither changes the saved stopped-container error.
	target.send <- `{"Action":"start","Actor":{"ID":"unrelated"}}`
	target.send <- `{"Action":"unpause","Actor":{"ID":"target"}}`
	eventually(t, func() bool { return inspections.Load() == 2 })
	if err := d.notify(ctx, bindingEvent{host: "unrelated"}); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(d.journal.stateFile)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("unchanged/unrelated event rewrote state", err)
	}
	// A disconnected target stream must inspect once after reconnecting.
	close(target.drop)
	target = receive(t, hostStreams)
	eventually(t, func() bool { return inspections.Load() == 3 })
	// An unrelated event after the source event waits until the writer has
	// finished processing it, without touching the binding.
	sourceEvent := func() {
		t.Helper()
		if err := d.notify(ctx, bindingEvent{source: true}); err != nil {
			t.Fatal(err)
		}
		if err := d.notify(ctx, bindingEvent{host: "unrelated"}); err != nil {
			t.Fatal(err)
		}
	}
	sourceEvent()
	if inspections.Load() != 3 {
		t.Error("unchanged socket caused reconciliation")
	}
	socketFile(t, business+".new")
	if err := os.Rename(business+".new", business); err != nil {
		t.Fatal(err)
	}
	sourceEvent()
	if inspections.Load() != 4 {
		t.Error("changed socket did not trigger recovery")
	}
	r := httptest.NewRequest("POST", controlPath, strings.NewReader(fmt.Sprintf(`{"args":["remove","target","--host",%q,"--socket-path","/sock"]}`, host)))
	w := httptest.NewRecorder()
	d.control(w, r)
	var response controlResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Error != "" {
		t.Fatal("remove failed", w.Code, w.Body.String())
	}
	receive(t, target.done)
	receive(t, rootless.done)
	cancel()
	d.wg.Wait()
	if len(d.watchers) != 0 {
		t.Fatal("last binding left subscriptions running")
	}
}

func TestUnrelatedEventDoesNotCreateStateAndFailedSaveRetries(t *testing.T) {
	dir := t.TempDir()
	d := &mountJournal{stateFile: dir + "/missing/bindings.json", store: bindingStore{Version: 1, Bindings: []binding{}}}
	if err := d.reconcile("unix:///host.sock", "unrelated"); err != nil {
		t.Fatal("unrelated event tried to save", err)
	}
	if err := d.save(); err == nil {
		t.Fatal("expected failed write")
	}
	if err := os.Mkdir(dir+"/missing", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.save(); err != nil {
		t.Fatal("failed save was not retried", err)
	}
	if _, err := loadBindings(d.stateFile); err != nil {
		t.Fatal("retry did not persist state", err)
	}
}

func TestFailedEventSubscriptionDoesNotReconcile(t *testing.T) {
	m, u := testManager(t)
	m.run = func([]string, []string, time.Duration, bool) (result, error) {
		t.Error("reconciled before successful subscription")
		return result{}, nil
	}
	d := newDaemon(t.Context(), &mountJournal{manager: m, user: u, sourceSocket: layout(u).Socket})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	watcher := &eventWatcher{}
	err := d.consumeEvents(context.Background(), server.Client(), server.URL, testHost, false, watcher)
	if err == nil || !strings.Contains(err.Error(), "503") || watcher.ready {
		t.Fatal("failed subscription treated as connected", err)
	}
}

func TestBusyJournalAllowsReadsAndCancelsWaitingWriters(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	m, u := testManager(t)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	m.service = serviceDRAM
	m.dramTransport = func(_ string) *http.Transport {
		return &http.Transport{DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("inspection failed")
		}}
	}
	d := newDaemon(ctx, &mountJournal{
		manager: m, user: u, sourceSocket: t.TempDir() + "/dram.sock",
		store: bindingStore{Version: 1, Bindings: []binding{}},
	})
	socketFile(t, d.journal.sourceSocket)
	d.start()
	defer func() {
		stop()
		d.wg.Wait()
	}()
	add := options{Command: "add", Host: "unix:///test.sock", Container: "busy", SocketPath: "/sock"}
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := d.submit(first, add)
		result <- err
	}()
	receive(t, started)
	wait, expire := context.WithTimeout(ctx, 100*time.Millisecond)
	defer expire()
	if _, err := d.submit(wait, add); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("waiting mutation was not cancelled", err)
	}
	for _, command := range []string{"list", "bindings", "status"} {
		read, done := context.WithTimeout(ctx, time.Second)
		resp, err := d.read(read, command)
		done()
		if err != nil || resp.Error != "" || command != "status" && resp.Output != "[]\n" {
			t.Fatal("journal read blocked or leaked state", command, resp, err)
		}
	}
	// The caller may disappear while the accepted operation completes.
	cancel()
	if err := receive(t, result); !errors.Is(err, context.Canceled) {
		t.Fatal("active caller did not cancel", err)
	}
	close(release)
	follow, done := context.WithTimeout(ctx, time.Second)
	defer done()
	resp, err := d.submit(follow, add)
	if err != nil || !strings.Contains(resp.Error, "inspection failed") || calls.Load() != 2 {
		t.Fatal("abandoned request blocked the next command or queued request ran", resp, err, calls.Load())
	}
	stop()
	if _, err := d.submit(t.Context(), add); !errors.Is(err, context.Canceled) {
		t.Fatal("accepted write after shutdown", err)
	}
}

func TestRemovedWatcherCannotRecoverReaddedBinding(t *testing.T) {
	m, u := testManager(t)
	m.run = func([]string, []string, time.Duration, bool) (result, error) {
		t.Fatal("stale subscription retried a new binding")
		return result{}, nil
	}
	d := newDaemon(t.Context(), &mountJournal{manager: m, user: u, store: bindingStore{Version: 1, Bindings: []binding{{Host: "test", Container: "id"}}}})
	d.watchers = map[string]*eventWatcher{"test": {}}
	stale := &eventWatcher{}
	if err := d.recoverEvent(bindingEvent{host: "test", id: "id", watcher: stale}); err != nil || stale.ready || d.watchers["test"].ready {
		t.Fatal("stale event consumed", err)
	}
}
