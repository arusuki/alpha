package process

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// Reconnect backoff bounds. A session that stayed up at least maxBackoff is
	// treated as healthy, so the next failure starts over at initialBackoff.
	initialBackoff = time.Second
	maxBackoff     = 30 * time.Second

	// eventBuffer absorbs the events that arrive while the process cache is
	// being dumped. A full buffer applies backpressure to the stream rather
	// than dropping, since dropping would recreate the loss it exists to cover.
	eventBuffer = 8192

	// alignInterval is how often the forest is reconciled with the agent's
	// process cache, the only recovery path for events the agent dropped.
	alignInterval = 30 * time.Second
)

// Alignment estimates how closely the tracked forest matches the agent's
// process cache at the last reconciliation. It is a best-effort number: the
// agent may drop events from its own buffer and the cache is only a sample.
// Evicted counts processes the cache no longer lists but that are still
// running, which is what a capacity-bounded cache looks like from here; a
// nonzero, growing value means the agent's process cache is too small.
type Alignment struct {
	At      time.Time `json:"at"`
	Matched int       `json:"matched"`
	Added   int       `json:"added"`
	Ghosts  int       `json:"ghosts"`
	Evicted int       `json:"evicted,omitempty"`
	Removed int       `json:"removed,omitempty"`
	Percent float64   `json:"aligned_percent"`
	Error   string    `json:"error,omitempty"`
}

// Status reports how the resident watcher is doing, so a reader can tell an
// empty forest from a disconnected one and judge how current it is.
type Status struct {
	Connected      bool       `json:"connected"`
	Bootstrapped   bool       `json:"bootstrapped"`
	Error          string     `json:"error,omitempty"`
	Since          time.Time  `json:"since"`
	LastObservedAt time.Time  `json:"last_observed_at,omitzero"`
	Reconnects     int        `json:"reconnects"`
	Alignment      *Alignment `json:"alignment,omitempty"`
}

// Watcher keeps a container process forest in memory for the lifetime of the
// process: each session subscribes to the event stream before dumping the
// agent's process cache, then replays the buffered events on top. Nothing is
// persisted.
//
// The Builder it owns is not safe for concurrent use, so every access goes
// through mu: the loop goroutine holds the write lock only while applying one
// event or reconciling, and Snapshot readers hold the read lock while rendering
// a copy.
type Watcher struct {
	src           Source
	prober        Prober
	started       time.Time
	alignInterval time.Duration
	mu            sync.RWMutex
	builder       *Builder
	status        Status
	cancel        context.CancelFunc
	stopped       chan struct{}
}

// NewWatcher starts collecting from src in the background. Cancelling parent,
// or calling Close, stops it.
func NewWatcher(parent context.Context, src Source) *Watcher {
	return newWatcher(parent, src, alignInterval, NewProcProber())
}

// newWatcher is NewWatcher with an explicit reconciliation period and liveness
// prober, so tests can drive alignment without waiting out the default and
// without depending on the host's procfs.
func newWatcher(parent context.Context, src Source, interval time.Duration, prober Prober) *Watcher {
	ctx, cancel := context.WithCancel(parent)
	started := time.Now()
	w := &Watcher{
		src:           src,
		prober:        prober,
		started:       started,
		alignInterval: interval,
		builder:       NewBuilder(),
		status:        Status{Since: started},
		cancel:        cancel,
		stopped:       make(chan struct{}),
	}
	go w.loop(ctx)
	return w
}

// loop runs sessions until ctx is cancelled, backing off between reconnects.
func (w *Watcher) loop(ctx context.Context) {
	defer close(w.stopped)
	defer w.src.Close()
	backoff := initialBackoff
	for {
		attempt := time.Now()
		err := w.session(ctx)
		if ctx.Err() != nil {
			return
		}
		w.disconnected(err)
		if time.Since(attempt) >= maxBackoff {
			backoff = initialBackoff
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

// session subscribes before dumping the process cache, so the events that occur
// in between are buffered instead of lost, then applies them on top of the dump.
func (w *Watcher) session(ctx context.Context) error {
	events, err := w.src.Subscribe(ctx)
	if err != nil {
		return err
	}
	builder := NewBuilder()
	stats := bootstrapInto(ctx, w.src, builder)
	if ctx.Err() == nil {
		w.publish(builder, stats)
	}

	ticker := time.NewTicker(w.alignInterval)
	defer ticker.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok || event.Err != nil {
				return event.Err
			}
			if ctx.Err() == nil {
				w.mu.Lock()
				if w.builder.Apply(event.Response) {
					w.status.LastObservedAt = time.Now()
					w.status.Connected = true
				}
				w.mu.Unlock()
			}
		case <-ticker.C:
			w.reconcile(ctx)
		}
	}
}

// A failed cache read must not erase the last observation. Live events can
// still update that tree while waiting for the next successful reconciliation.
func (w *Watcher) publish(builder *Builder, stats Stats) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if stats.BootstrapOK {
		w.builder = builder
		w.status.LastObservedAt = time.Now()
	}
	w.status.Bootstrapped = stats.BootstrapOK
	w.status.Connected = stats.BootstrapError == nil
	w.status.Error = monitorError(stats.BootstrapError)
	w.status.Alignment = nil
}

// gRPC wraps Unix dial errors as status text, including private socket paths.
// Keep the actionable reason in the API and unexpected details in worker logs.
func monitorError(err error) string {
	if err == nil {
		return ""
	}
	s, ok := status.FromError(err)
	if !ok {
		return err.Error()
	}
	detail := strings.ToLower(s.Message())
	switch {
	case s.Code() == codes.PermissionDenied || s.Code() == codes.Unauthenticated || strings.Contains(detail, "permission denied"):
		return "worker 无权访问 Tetragon，请检查服务授权和套接字权限。"
	case s.Code() == codes.DeadlineExceeded || strings.Contains(detail, "timeout"):
		return "Tetragon 响应超时，请检查节点服务状态和负载。"
	case s.Code() == codes.ResourceExhausted:
		return "Tetragon 已达到资源限制，请检查节点负载和监控服务配置。"
	case s.Code() == codes.Unimplemented:
		return "Tetragon 不支持所需的监控接口，请核对节点服务版本。"
	case s.Code() == codes.Unavailable && strings.Contains(detail, "no such file or directory"):
		return "未找到 Tetragon 套接字，请检查节点服务是否已启动，并核对 --tetragon-socket 配置。"
	case s.Code() == codes.Unavailable && strings.Contains(detail, "connection refused"):
		return "Tetragon 拒绝连接，请检查节点服务是否正在监听配置的套接字。"
	case s.Code() == codes.Unavailable && strings.Contains(detail, "dial unix") && strings.Contains(detail, "invalid argument"):
		return "Tetragon 套接字路径无效，请核对 --tetragon-socket 配置和路径长度。"
	case s.Code() == codes.Unavailable:
		return "Tetragon 连接中断，请检查节点服务状态和套接字配置。"
	default:
		log.Printf("Tetragon: %v", err)
		return fmt.Sprintf("Tetragon 请求失败（%s），请查看 worker 日志。", s.Code())
	}
}

// disconnected records why a session ended. A clean end of stream is still a
// disconnect worth reconnecting from.
func (w *Watcher) disconnected(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status.Connected = false
	w.status.Reconnects++
	if err == nil {
		w.status.Error = "Tetragon 事件流已结束，正在重连。"
		return
	}
	w.status.Error = monitorError(err)
}

// reconcile aligns the forest with a fresh dump of the agent's process cache
// and records how well they agree. A failed or missing dump only refreshes the
// estimate; only a successful dump can drop a process, and only once the
// liveness prober fails to confirm it is still running.
func (w *Watcher) reconcile(ctx context.Context) {
	live, err := dumpProcesses(ctx, w.src)
	if errors.Is(err, ErrNoBootstrap) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.status.Alignment = &Alignment{At: time.Now(), Error: monitorError(err)}
		return
	}
	drift := w.builder.Reconcile(live, w.alignInterval, w.prober)
	w.status.Connected = true
	w.status.Bootstrapped = true
	w.status.Error = ""
	w.status.LastObservedAt = time.Now()
	w.status.Alignment = &Alignment{
		At:      w.status.LastObservedAt,
		Matched: drift.Matched,
		Added:   drift.Added,
		Ghosts:  drift.Ghosts,
		Evicted: drift.Evicted,
		Removed: drift.Removed,
		Percent: alignedPercent(drift),
	}
}

// alignedPercent is the share of processes the forest and the cache agree on,
// out of everything either of them still knows about, so both a missing process
// and a lingering one lower it. Processes just dropped are in neither, since
// they are gone from the forest and were already absent from the cache. An
// evicted process counts against the total because the forest knows it and the
// cache does not: it is a real disagreement, and the separate evicted count
// attributes it to the agent's cache rather than to our tracking.
func alignedPercent(drift Drift) float64 {
	total := drift.Matched + drift.Added + drift.Ghosts + drift.Evicted
	if total == 0 {
		return 100
	}
	return math.Round(1000*float64(drift.Matched)/float64(total)) / 10
}

// CapturedAt is when this snapshot was rendered. Only cache reads and
// lifecycle events advance LastObservedAt, never a browser refresh.
func (w *Watcher) Snapshot(includeHost bool) (*Forest, Status) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	forest := w.builder.Snapshot(Options{
		IncludeHost:  includeHost,
		CapturedAt:   time.Now(),
		Duration:     time.Since(w.started),
		Bootstrapped: w.status.Bootstrapped,
	})
	return forest, w.status
}

// Close stops the loop and releases the source. It is safe to call twice.
func (w *Watcher) Close() {
	w.cancel()
	<-w.stopped
}
