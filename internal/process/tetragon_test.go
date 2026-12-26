package process

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func TestMissingTetragonSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "absent.sock")
	source, err := Dial(socket)
	if err != nil {
		t.Fatal(err)
	}
	w := NewWatcher(t.Context(), source)
	defer w.Close()
	waitFor(t, "connection failure", func() bool {
		_, s := w.Snapshot(false)
		return s.Reconnects > 0
	})
	for range 2 {
		f, s := w.Snapshot(false)
		raw, err := json.Marshal(s)
		if err != nil || s.Connected || !s.LastObservedAt.IsZero() || f.CapturedAt.IsZero() || strings.Contains(string(raw), "last_observed_at") {
			t.Fatal("reported a successful observation without a source", f, s, err)
		}
		if !strings.Contains(s.Error, "Tetragon 套接字") || strings.Contains(s.Error, socket) || strings.Contains(s.Error, "rpc error") {
			t.Fatal("exposed private socket details or lost diagnosis", s.Error)
		}
	}
}

func TestTetragonDiagnosticsPreserveCauseWithoutSocketPath(t *testing.T) {
	for _, tc := range []struct {
		code         codes.Code
		detail, want string
	}{
		{codes.Unavailable, "connection refused", "拒绝连接"},
		{codes.Unavailable, "permission denied", "权限"},
		{codes.DeadlineExceeded, "", "超时"},
		{codes.Unimplemented, "", "版本"},
		{codes.Unavailable, "invalid argument", "路径"},
		{codes.ResourceExhausted, "", "资源"},
		{codes.Internal, "", "Internal"},
	} {
		message := monitorError(status.Error(tc.code, "dial unix /private/worker.sock: "+tc.detail))
		if !strings.Contains(message, tc.want) || strings.Contains(message, "/private/") || strings.Contains(message, "rpc error") {
			t.Fatal(tc, message)
		}
	}
}

func TestFailedCacheRetryKeepsLastObservation(t *testing.T) {
	w := Watcher{builder: NewBuilder(), started: time.Now()}
	b := NewBuilder()
	b.Observe(cachedProc("active"))
	w.publish(b, Stats{BootstrapOK: true})
	_, before := w.Snapshot(false)
	w.disconnected(status.Error(codes.Unavailable, "connection refused"))
	w.publish(NewBuilder(), Stats{BootstrapError: status.Error(codes.PermissionDenied, "/private/socket")})
	f, after := w.Snapshot(false)
	if after.Connected || after.Bootstrapped || !strings.Contains(after.Error, "权限") || after.LastObservedAt.IsZero() || !after.LastObservedAt.Equal(before.LastObservedAt) || !execIDs(containerOf(f, "abc123"))["active"] {
		t.Fatal(f, after)
	}
}
