package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// The WebSocket is serial. At most one background read can contend with
// interactive requests and heartbeats, regardless of the number of streams.
type progressStreams struct {
	mu      sync.Mutex
	feeds   map[string]*progressFeed
	clients int
	reading chan struct{}
}

type progressFeed struct {
	cancel    context.CancelFunc
	wake      chan struct{}
	listeners map[chan []byte]struct{}
	latest    []byte
}

func newProgressStreams() *progressStreams {
	return &progressStreams{feeds: make(map[string]*progressFeed), reading: make(chan struct{}, 1)}
}

func (p *progressStreams) subscribe(hub *Hub, token string) chan []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clients >= 128 {
		return nil
	}
	p.clients++
	f := p.feeds[token]
	if f == nil {
		ctx, cancel := context.WithCancel(context.Background())
		f = &progressFeed{cancel: cancel, wake: make(chan struct{}, 1), listeners: make(map[chan []byte]struct{})}
		p.feeds[token] = f
		go p.poll(ctx, hub, token, f)
	}
	ch := make(chan []byte, 1)
	f.listeners[ch] = struct{}{}
	if f.latest != nil {
		ch <- f.latest
	}
	return ch
}

func (p *progressStreams) unsubscribe(token string, ch chan []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.feeds[token]
	delete(f.listeners, ch)
	p.clients--
	if len(f.listeners) == 0 {
		delete(p.feeds, token)
		f.cancel()
	}
}

func (p *progressStreams) refresh(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.feeds[token]; f != nil {
		select {
		case f.wake <- struct{}{}:
		default:
		}
	}
}

func (p *progressStreams) publish(f *progressFeed, frame []byte, delay time.Duration) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if bytes.Equal(f.latest, frame) {
		delay = min(4*time.Second, 2*delay)
	} else {
		delay = time.Second
	}
	f.latest = frame
	for ch := range f.listeners {
		// A slow browser only needs the latest complete snapshot.
		select {
		case <-ch:
		default:
		}
		ch <- frame
	}
	return delay
}

func (p *progressStreams) poll(ctx context.Context, hub *Hub, token string, f *progressFeed) {
	delay := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case p.reading <- struct{}{}:
		}
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		body, err := hub.Call(callCtx, Request{Action: "resources", Token: token})
		cancel()
		<-p.reading
		if ctx.Err() != nil {
			return
		}
		event := "progress"
		if err != nil {
			event = "problem"
			body, _ = json.Marshal(map[string]string{"error": err.Error()})
		}
		frame := fmt.Appendf(nil, "event: %s\ndata: %s\n\n", event, body)
		delay = p.publish(f, frame, delay)
		select {
		case <-ctx.Done():
			return
		case <-f.wake:
			delay = time.Second
		case <-time.After(delay):
		}
	}
}
