package process

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
	"google.golang.org/grpc"
)

type delayedTetragon struct {
	tetragon.UnimplementedFineGuidanceSensorsServer
}

func (delayedTetragon) GetDebug(context.Context, *tetragon.GetDebugRequest) (*tetragon.GetDebugResponse, error) {
	return &tetragon.GetDebugResponse{}, nil
}

func (delayedTetragon) GetEvents(_ *tetragon.GetEventsRequest, stream grpc.ServerStreamingServer[tetragon.GetEventsResponse]) error {
	old := cachedProc("old")
	for _, event := range []*tetragon.GetEventsResponse{execEvent(old), exitEvent(old), execEvent(cachedProc("live"))} {
		if err := stream.Send(event); err != nil {
			return err
		}
	}
	return nil
}

func TestTetragonCanStartAfterWorker(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tetragon.sock")
	source, err := Dial(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err = source.Bootstrap(ctx); err == nil {
		t.Fatal("absent socket succeeded")
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	tetragon.RegisterFineGuidanceSensorsServer(server, delayedTetragon{})
	go server.Serve(listener)
	defer server.Stop()
	for {
		if _, err = source.Bootstrap(ctx); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("late service never connected", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	builder := NewBuilder()
	stats, err := Collect(ctx, source, builder)
	if err != nil || !stats.BootstrapOK || stats.Exec != 2 || stats.Exit != 1 {
		t.Fatal("finite gRPC stream", stats, err)
	}
	ids := execIDs(containerOf(builder.Snapshot(Options{}), "abc123"))
	if !ids["live"] || ids["old"] {
		t.Fatal("missing buffered responses before EOF", ids)
	}
}
