package mihomo

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

type delayedTransport struct {
	http.RoundTripper
	path    string
	started chan struct{}
	resume  chan struct{}
}

func (d delayedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.RoundTripper.RoundTrip(r)
	if r.Method != http.MethodGet || r.URL.Path != d.path || err != nil {
		return resp, err
	}
	close(d.started)
	select {
	case <-r.Context().Done():
		resp.Body.Close()
		return nil, r.Context().Err()
	case <-d.resume:
		return resp, nil
	}
}

func runningProxy(t *testing.T, path string) (*Manager, delayedTransport) {
	t.Helper()
	h, err := New(testDB(t))
	must(t, err)
	t.Cleanup(h.Close)
	must(t, h.Apply(t.Context(), fakeBundle(t)))
	must(t, h.Service(t.Context(), "start", "admin"))
	d := delayedTransport{h.current.client.Transport, path, make(chan struct{}), make(chan struct{})}
	h.current.client.Transport = d
	return h, d
}

func TestSlowStatusDoesNotBlockSelectionOrReturnStaleGroups(t *testing.T) {
	h, delay := runningProxy(t, "/proxies")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan Status, 1)
	go func() { result <- h.Status(ctx) }()
	select {
	case <-delay.started:
	case <-ctx.Done():
		t.Fatal("status request never reached core")
	}
	must(t, h.Select(ctx, "PROXY", "美国 A", "admin"))
	close(delay.resume)
	got := <-result
	if got.Ready || got.Groups[0].Now != "美国 A" {
		t.Fatal("old live response replaced newer selection", got)
	}
}

func TestCloseCancelsActiveSelectionAndWaitingWriter(t *testing.T) {
	h, delay := runningProxy(t, "/proxies/PROXY")
	result := make(chan error, 1)
	go func() { result <- h.Select(t.Context(), "PROXY", "美国 A", "admin") }()
	select {
	case <-delay.started:
	case <-time.After(5 * time.Second):
		t.Fatal("selection did not reach core")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := h.Service(ctx, "stop", "admin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("cancelled request reached service", err)
	}
	if s := h.Status(t.Context()); !s.Running || s.Ready || !s.Enabled {
		t.Fatal("invalid snapshot during selection", s)
	}
	closed := make(chan struct{})
	go func() {
		h.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("close failed to interrupt selection")
	}
	if err := <-result; err == nil {
		t.Fatal("interrupted selection reported success")
	}
	if s := h.Status(t.Context()); s.Running || !s.Enabled || s.Groups[0].Now == "美国 A" {
		t.Fatal("unexpected shutdown state", s)
	}
	if err := h.Service(t.Context(), "start", "admin"); err == nil {
		t.Fatal("accepted operation after close")
	}
}
