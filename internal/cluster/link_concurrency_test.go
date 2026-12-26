package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	link "project-alpha/internal/interconnect"
	"project-alpha/internal/platform"
)

func concurrentLinkRequest(t *testing.T, f *fixture, op linkChange) <-chan *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.request(t, "POST", link.ControlPath, op) }()
	return done
}

func linkResponse(t *testing.T, done <-chan *httptest.ResponseRecorder, want int) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case resp := <-done:
		requireStatus(t, resp, want)
		return resp
	case <-time.After(5 * time.Second):
		t.Fatal("interconnect request blocked behind another worker call")
		return nil
	}
}

func TestAttachmentRechecksRevisionAndReservesOnlyItsContainer(t *testing.T) {
	f := setup(t)
	d := &deliveryWorker{ref: link.Ref{Node: strings.Repeat("a", 32), Container: strings.Repeat("a", 64)}}
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var first atomic.Bool
	w, s := worker(t, d.ref.Node, Inventory{}, moduleFunc(func(out http.ResponseWriter, r *http.Request, u platform.User) (int, any, error) {
		if r.URL.Path == link.WorkerPath && r.Method == "GET" && first.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
		return d.dispatch(out, r, u)
	}))
	add(t, f, w, s, "worker")
	attach := concurrentLinkRequest(t, f, linkChange{Action: "attach", Endpoint: d.ref})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("attach did not inspect the worker")
	}
	if !f.control.links.mu.TryLock() {
		t.Fatal("probing while holding the delivery lock")
	}
	f.control.links.mu.Unlock()
	path := "/api/cluster/nodes/" + d.ref.Node + "/api/containers/" + d.ref.Container + "/release"
	requireStatus(t, f.request(t, "POST", path, map[string]string{}), 409)
	pool := netip.MustParsePrefix("10.233.0.0/16")
	linkResponse(t, concurrentLinkRequest(t, f, linkChange{Action: "settings", Pool: pool}), 200)
	unblock()
	linkResponse(t, attach, 409)
	v, err := f.control.links.linkView()
	if err != nil || v.Revision != 1 || v.Pool != pool || len(v.Endpoints) != 0 {
		t.Fatal("stale worker inspection overwrote newer settings", v, err)
	}
	changeLinks(t, f, linkChange{Action: "attach", Endpoint: d.ref})
}

func TestNewerLinkRevisionConvergesAfterSlowDelivery(t *testing.T) {
	f := setup(t)
	a := addDeliveryWorker(t, f, "a", "192.0.2.1")
	b := addDeliveryWorker(t, f, "b", "192.0.2.2")
	changeLinks(t, f, linkChange{Action: "attach", Endpoint: a.ref})
	before := changeLinks(t, f, linkChange{Action: "attach", Endpoint: b.ref})
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	a.Lock()
	a.block, a.started = release, started
	baseline := a.executions
	a.Unlock()
	first := concurrentLinkRequest(t, f, linkChange{Action: "save", Revision: before.Revision, Connection: link.Connection{A: a.ref, B: b.ref, Enabled: true, Rules: []link.Rule{{Direction: "ab", Protocol: "all", Enabled: true}}}})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start first apply")
	}
	during, err := f.control.links.linkView()
	if err != nil || len(during.Connections) != 1 {
		t.Fatal(during, err)
	}
	second := concurrentLinkRequest(t, f, linkChange{Action: "disable", ID: during.Connections[0].ID, Revision: during.Revision})
	resp := linkResponse(t, second, 200)
	var latest linkView
	if err = json.Unmarshal(resp.Body.Bytes(), &latest); err != nil || latest.Revision != during.Revision+1 || latest.Connections[0].Enabled {
		t.Fatal("second change was not committed independently", latest, err)
	}
	a.Lock()
	running, attempts := a.applying, a.executions
	a.Unlock()
	if running != during.Revision || attempts != baseline+1 {
		t.Fatal("concurrent updates reached the same worker", running, attempts)
	}
	unblock()
	linkResponse(t, first, 200)
	awaitLinkDelivery(t, "a slow acknowledgement stranded the newer desired revision", func() bool {
		var confirmed int
		if err := f.db.SQL.QueryRow("SELECT count(*) FROM link_nodes WHERE applied=? AND desired=applied AND error=''", latest.Revision).Scan(&confirmed); err != nil {
			t.Fatal(err)
		}
		return confirmed == 2
	})
	a.Lock()
	defer a.Unlock()
	if a.executions != baseline+2 || a.applied != latest.Revision {
		t.Fatal("superseded worker received duplicate or stale policy", a.applied, a.executions)
	}
}

func TestFailedAcknowledgementTransactionRetriesWithoutReapplying(t *testing.T) {
	f := setup(t)
	d := addDeliveryWorker(t, f, "a", "192.0.2.1")
	v := changeLinks(t, f, linkChange{Action: "attach", Endpoint: d.ref})
	if _, err := f.db.SQL.Exec(`CREATE TRIGGER reject_ack BEFORE UPDATE OF applied ON link_nodes
 BEGIN SELECT RAISE(ABORT,'reject acknowledgement'); END`); err != nil {
		t.Fatal(err)
	}
	resp := f.request(t, "POST", link.ControlPath, linkChange{Action: "detach", Endpoint: d.ref, Revision: v.Revision})
	requireStatus(t, resp, 500)
	after, err := f.control.links.linkView()
	if err != nil || len(after.Endpoints) != 1 || !after.Endpoints[0].Removing || after.Nodes[0].Applied != v.Revision || after.Nodes[0].Desired != v.Revision+1 {
		t.Fatal("failed acknowledgement released or advanced local state", after, err)
	}
	d.Lock()
	attempts, applied := d.executions, d.applied
	d.Unlock()
	if applied != after.Revision {
		t.Fatal("worker operation did not finish", applied)
	}
	if _, err = f.db.SQL.Exec("DROP TRIGGER reject_ack"); err != nil {
		t.Fatal(err)
	}
	awaitLinkDelivery(t, "database recovery never acknowledged the completed withdrawal", func() bool {
		current, err := f.control.links.linkView()
		if err != nil {
			t.Fatal(err)
		}
		return len(current.Endpoints) == 0 && current.Nodes[0].Applied == after.Revision && current.Nodes[0].Error == ""
	})
	d.Lock()
	defer d.Unlock()
	if d.executions != attempts {
		t.Fatal("replayed confirmed worker state", d.executions, attempts)
	}
}

func TestLinkShutdownCancelsPendingInspection(t *testing.T) {
	f := setup(t)
	started := make(chan struct{})
	unblock := make(chan struct{})
	defer close(unblock)
	ref := link.Ref{Node: strings.Repeat("a", 32), Container: strings.Repeat("c", 64)}
	w, s := worker(t, ref.Node, Inventory{}, moduleFunc(func(_ http.ResponseWriter, r *http.Request, _ platform.User) (int, any, error) {
		if r.URL.Path != link.WorkerPath {
			return 404, nil, nil
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
		return 503, nil, nil
	}))
	add(t, f, w, s, "blocked-worker")
	attach := concurrentLinkRequest(t, f, linkChange{Action: "attach", Endpoint: ref})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("attach did not reach worker")
	}
	done := make(chan struct{})
	go func() {
		f.control.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel request")
	}
	linkResponse(t, attach, 409)
	requireStatus(t, f.request(t, "POST", link.ControlPath, linkChange{Action: "retry"}), 503)
	v, err := f.control.links.linkView()
	if err != nil || v.Revision != 0 || len(v.Endpoints) != 0 {
		t.Fatal("shutdown admitted a stale write", v, err)
	}
}
