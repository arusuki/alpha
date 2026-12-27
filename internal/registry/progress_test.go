package registry

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"project-alpha/internal/platform"
)

func progressServer(t *testing.T, dispatch Dispatch) *Server {
	t.Helper()
	db, err := platform.OpenDatabase(t.TempDir(), Initialize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	id, err := db.CheckMode("registry")
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(db, "Abcd1234", platform.RandomHex(32), nil, false)
	web := httptest.NewServer(s)
	t.Cleanup(web.Close)
	t.Cleanup(s.Hub.Close)
	startLink(t, web.URL, s.Hub.Token, platform.RandomHex(16), id, dispatch)
	awaitLink(t, s.Hub)
	return s
}

func checkStreams(t *testing.T, p *progressStreams, clients, feeds int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clients != clients || len(p.feeds) != feeds {
		t.Fatalf("got %d clients / %d feeds, want %d / %d", p.clients, len(p.feeds), clients, feeds)
	}
}

func TestProgressCoalescesTabsAndCapsStreams(t *testing.T) {
	var calls atomic.Int32
	s := progressServer(t, func(_ context.Context, r Request) (any, error) {
		if r.Action != "resources" || r.Token != "same" {
			t.Errorf("wrong action or token: %s", r.Action)
		}
		return map[string]int32{"revision": calls.Add(1)}, nil
	})
	tabs := make([]chan []byte, 128)
	for i := range tabs {
		tabs[i] = s.streams.subscribe(s.Hub, "same")
	}
	checkStreams(t, s.streams, 128, 1)
	w := httptest.NewRecorder()
	s.events(w, httptest.NewRequest("GET", "/", nil), &session{Token: "other", Expires: platform.Now() + 1})
	if w.Code != 503 {
		t.Fatalf("accepted stream 129: %d", w.Code)
	}
	for _, ch := range tabs {
		select {
		case frame := <-ch:
			if string(frame) != "event: progress\ndata: {\"revision\":1}\n\n" {
				t.Fatalf("unexpected frame %q", frame)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing shared response")
		}
		s.streams.unsubscribe("same", ch)
	}
	if calls.Load() != 1 {
		t.Fatalf("128 subscribers made %d RPCs", calls.Load())
	}
	checkStreams(t, s.streams, 0, 0)
}

func TestProgressIdleBackoffAndRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(nil, "", "", nil, false)
		defer s.Hub.Close()
		ch := s.streams.subscribe(s.Hub, "offline")
		defer s.streams.unsubscribe("offline", ch)
		check := func(delay time.Duration) {
			t.Helper()
			started := time.Now()
			frame := <-ch
			if elapsed := time.Since(started); elapsed != delay || !strings.HasPrefix(string(frame), "event: problem\ndata: ") {
				t.Fatalf("delay %v want %v, frame %q", elapsed, delay, frame)
			}
		}
		for _, seconds := range []int{0, 1, 2, 4, 4} {
			check(time.Duration(seconds) * time.Second)
		}
		s.streams.refresh("offline")
		check(0)
		f := &progressFeed{latest: []byte("before")}
		if delay := s.streams.publish(f, []byte("after"), 4*time.Second); delay != time.Second {
			t.Fatal("changed response did not reset backoff", delay)
		}
	})
}

func TestProgressExpiryDisconnectAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(nil, "", "", nil, false)
		open := func(expires float64) context.CancelFunc {
			ctx, cancel := context.WithCancel(t.Context())
			req := httptest.NewRequestWithContext(ctx, "GET", "/", nil)
			go s.events(httptest.NewRecorder(), req, &session{Token: "shared", Expires: expires})
			return cancel
		}
		now := platform.Now()
		cancel := open(now + 60)
		defer open(now + 1)()
		defer open(now + 60)()
		synctest.Wait()
		checkStreams(t, s.streams, 3, 1)
		cancel()
		synctest.Wait()
		checkStreams(t, s.streams, 2, 1)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		checkStreams(t, s.streams, 1, 1)
		s.Hub.Close()
		s.Hub.Close()
		synctest.Wait()
		checkStreams(t, s.streams, 0, 0)
	})
}

type oneEvent struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w oneEvent) Flush() {
	w.ResponseRecorder.Flush()
	w.cancel()
}

func TestProgressContentionWithInteractiveRPCs(t *testing.T) {
	const clients = 128
	var reads atomic.Int32
	var once sync.Once
	first, release := make(chan struct{}), make(chan struct{})
	s := progressServer(t, func(ctx context.Context, r Request) (any, error) {
		if r.Action == "resources" {
			if reads.Add(1) == 1 {
				close(first)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			time.Sleep(2 * time.Millisecond)
			return map[string]string{"session": r.Token}, nil
		}
		return map[string]string{"action": r.Action}, nil
	})
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var wg sync.WaitGroup
	defer func() {
		once.Do(func() { close(release) })
		cancel()
		wg.Wait()
	}()
	for i := range clients {
		wg.Go(func() {
			stream, stop := context.WithCancel(ctx)
			defer stop()
			w := oneEvent{httptest.NewRecorder(), stop}
			token := fmt.Sprint(i)
			s.events(w, httptest.NewRequestWithContext(stream, "GET", "/", nil), &session{Token: token, Expires: platform.Now() + 60})
			want := fmt.Sprintf("event: progress\ndata: {\"session\":%q}\n\n", token)
			if w.Header().Get("Content-Type") != "text/event-stream" || w.Body.String() != want {
				t.Errorf("unexpected SSE response for %d: %q", i, w.Body.String())
			}
		})
	}
	for ctx.Err() == nil {
		s.streams.mu.Lock()
		n := s.streams.clients
		s.streams.mu.Unlock()
		if n == clients {
			break
		}
		time.Sleep(time.Millisecond)
	}
	checkStreams(t, s.streams, clients, clients)
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("no background request")
	}
	actions := []string{"options", "register", "retry", "ping"}
	ready, done := make(chan struct{}, len(actions)), make(chan error, len(actions))
	interactiveStart := time.Now()
	for _, action := range actions {
		go func() {
			ready <- struct{}{}
			_, err := s.Hub.Call(ctx, Request{Action: action})
			done <- err
		}()
	}
	for range actions {
		<-ready
	}
	once.Do(func() { close(release) })
	for range actions {
		if err := <-done; err != nil {
			t.Fatal("interactive request failed", err)
		}
	}
	t.Logf("%d active progress feeds, %d interactive RPCs including ping in %v, %d background reads started", clients, len(actions), time.Since(interactiveStart), reads.Load())
	if reads.Load() > 10 {
		t.Fatal("interactive requests queued behind progress reads", reads.Load())
	}
	wg.Wait()
	checkStreams(t, s.streams, 0, 0)
	if reads.Load() != clients {
		t.Fatal("unexpected number of resources reads", reads.Load())
	}
	t.Logf("all %d SSE clients received one token-specific response and disconnected in %v", clients, time.Since(start))
}
