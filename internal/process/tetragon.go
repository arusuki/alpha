package process

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// DefaultSocket is the Unix socket the Tetragon agent listens on.
const DefaultSocket = "/var/run/tetragon/tetragon.sock"

// ErrNoBootstrap reports that a source can only deliver live events and cannot
// list the processes that already exist.
var ErrNoBootstrap = errors.New("source cannot list existing processes")

// Source delivers process lifecycle information. Bootstrap is optional: it
// returns ErrNoBootstrap when the source cannot enumerate running processes.
type Source interface {
	Bootstrap(ctx context.Context) ([]*tetragon.Process, error)
	Subscribe(ctx context.Context) (<-chan StreamEvent, error)
	Close() error
}

// StreamEvent carries one response or the terminal stream error. The source
// closes the channel after the last delivery, including on cancellation.
type StreamEvent struct {
	Response *tetragon.GetEventsResponse
	Err      error
}

// Tetragon is a live source backed by the Tetragon gRPC API.
type Tetragon struct {
	conn   *grpc.ClientConn
	client tetragon.FineGuidanceSensorsClient
}

// Dial creates a lazy connection, even when the service has not created its
// socket yet. The resident watcher's existing reconnect loop covers later
// starts and socket replacement without restarting the worker.
func Dial(socket string) (*Tetragon, error) {
	if socket == "" {
		socket = DefaultSocket
	}
	conn, err := grpc.NewClient("passthrough:///tetragon",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}),
	)
	if err != nil {
		return nil, err
	}
	return &Tetragon{conn: conn, client: tetragon.NewFineGuidanceSensorsClient(conn)}, nil
}

// Bootstrap dumps the Tetragon process cache, which is what makes processes
// that started before collection visible in the first snapshot.
func (t *Tetragon) Bootstrap(ctx context.Context) ([]*tetragon.Process, error) {
	resp, err := t.client.GetDebug(ctx, &tetragon.GetDebugRequest{
		Flag: tetragon.ConfigFlag_CONFIG_FLAG_DUMP_PROCESS_CACHE,
		Arg: &tetragon.GetDebugRequest_Dump{Dump: &tetragon.DumpProcessCacheReqArgs{
			SkipZeroRefcnt: true,
		}},
	})
	if err != nil {
		return nil, err
	}
	processes := resp.GetProcesses().GetProcesses()
	out := make([]*tetragon.Process, 0, len(processes))
	for _, internal := range processes {
		if p := internal.GetProcess(); p != nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// Subscribe starts the RPC before returning so that a following cache dump
// overlaps event collection. A full queue backpressures the gRPC reader.
func (t *Tetragon) Subscribe(ctx context.Context) (<-chan StreamEvent, error) {
	stream, err := t.client.GetEvents(ctx, &tetragon.GetEventsRequest{
		AllowList: []*tetragon.Filter{{
			EventSet: []tetragon.EventType{tetragon.EventType_PROCESS_EXEC, tetragon.EventType_PROCESS_EXIT},
		}},
	})
	if err != nil {
		return nil, err
	}
	events := make(chan StreamEvent, eventBuffer)
	go func() {
		defer close(events)
		for ctx.Err() == nil {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			select {
			case events <- StreamEvent{Response: resp, Err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return events, nil
}

func (t *Tetragon) Close() error { return t.conn.Close() }

// Stats records what a collection run observed.
type Stats struct {
	BootstrapOK    bool
	Bootstrapped   int
	BootstrapError error
	Exec           int
	Exit           int
}

const bootstrapTimeout = 20 * time.Second

func dumpProcesses(ctx context.Context, src Source) ([]*tetragon.Process, error) {
	ctx, cancel := context.WithTimeout(ctx, bootstrapTimeout)
	defer cancel()
	return src.Bootstrap(ctx)
}

// bootstrapInto fills the builder from the source's process cache. A source
// that cannot list existing processes reports ErrNoBootstrap, which is not
// fatal; any other failure is recorded on the stats so a stream-only collection
// still runs.
func bootstrapInto(ctx context.Context, src Source, builder *Builder) Stats {
	var stats Stats
	processes, err := dumpProcesses(ctx, src)
	switch {
	case errors.Is(err, ErrNoBootstrap):
	case err != nil:
		stats.BootstrapError = err
	default:
		stats.BootstrapOK = true
		stats.Bootstrapped = len(processes)
		builder.ObserveAll(processes)
	}
	return stats
}

func (s *Stats) apply(builder *Builder, resp *tetragon.GetEventsResponse) {
	if resp.GetProcessExec() != nil {
		s.Exec++
	} else if resp.GetProcessExit() != nil {
		s.Exit++
	}
	builder.Apply(resp)
}

// Collect subscribes before reading the cache. An unavailable cache degrades
// to event-only collection, and cancellation ends the collection window.
func Collect(ctx context.Context, src Source, builder *Builder) (Stats, error) {
	var stats Stats
	events, err := src.Subscribe(ctx)
	if err == nil {
		stats = bootstrapInto(ctx, src, builder)
		for event := range events {
			if event.Err != nil {
				err = event.Err
				break
			}
			stats.apply(builder, event.Response)
		}
	}
	if ctx.Err() == nil {
		return stats, err
	}
	return stats, nil
}
