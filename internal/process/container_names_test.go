package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
)

func testEndpoint() (string, error) { return "unix:///test/docker.sock", nil }

func TestContainerNamesAndRefresh(t *testing.T) {
	full := strings.Repeat("a", 64)
	calls := 0
	values := map[string]string{full: "training-worker"}
	var readErr error
	names := &containerNames{host: "unix:///test/docker.sock", endpoint: testEndpoint, read: func(context.Context, string) (map[string]string, error) {
		calls++
		return values, readErr
	}}
	groups := []*Container{{ID: full}, {ID: full[:15]}, {ID: "docker://" + full}, {ID: "unknown", Name: "from-tetragon"}}
	names.apply(context.Background(), groups)
	for _, group := range groups[:3] {
		if group.Name != "training-worker" {
			t.Fatalf("name missing for %s: %+v", group.ID, group)
		}
	}
	if groups[3].Name != "from-tetragon" {
		t.Fatal("lost Tetragon name")
	}
	names.apply(context.Background(), groups)
	if calls != 1 {
		t.Fatal("polling bypassed name cache")
	}
	values = map[string]string{full: "renamed-worker", strings.Repeat("a", 15) + strings.Repeat("b", 49): "other"}
	names.next = time.Time{}
	groups = []*Container{{ID: full}, {ID: full[:15]}}
	names.apply(context.Background(), groups)
	if groups[0].Name != "renamed-worker" || groups[1].Name != "" {
		t.Fatalf("rename or ambiguous prefix handled incorrectly: %+v %+v", groups[0], groups[1])
	}
	readErr = errors.New("docker unavailable")
	names.next = time.Time{}
	groups = []*Container{{ID: full}}
	names.apply(context.Background(), groups)
	if groups[0].Name != "renamed-worker" {
		t.Fatal("temporary failure erased known name")
	}
}

func TestForestIncludesTetragonContainerName(t *testing.T) {
	b := NewBuilder()
	p := proc("init", "", "/bin/sh", "", "container-id", 1, 0)
	p.Pod = &tetragon.Pod{Container: &tetragon.Container{Id: "container-id", Name: "training-worker"}}
	b.Observe(p)
	b.Observe(proc("child", "init", "/bin/sleep", "", "", 2, time.Second))
	group := onlyContainer(t, b.Snapshot(Options{}), "container-id")
	if group.Name != "training-worker" || group.ProcessCount != 2 {
		t.Fatalf("missing container metadata: %+v", group)
	}
}

func TestContainerNamesConcurrentRefresh(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := &containerNames{host: "unix:///test/docker.sock", endpoint: testEndpoint, values: map[string]string{"id": "old"}, read: func(ctx context.Context, _ string) (map[string]string, error) {
		close(started)
		select {
		case <-release:
			return map[string]string{"id": "new"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	done := make(chan string, 1)
	go func() { done <- n.snapshot(ctx)["id"] }()
	<-started
	other := make(chan string, 1)
	go func() { other <- n.snapshot(ctx)["id"] }()
	select {
	case old := <-other:
		if old != "old" {
			t.Fatal("did not reuse previous snapshot", old)
		}
	case <-time.After(time.Second):
		t.Fatal("concurrent reader blocked on refresh")
	}
	close(release)
	if name := <-done; name != "new" || n.snapshot(ctx)["id"] != "new" {
		t.Fatal("refresh was not published")
	}
}

func TestContainerNamesRetriesAfterFailureAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	n := &containerNames{host: "unix:///test/docker.sock", endpoint: testEndpoint, values: map[string]string{"id": "previous"}, read: func(context.Context, string) (map[string]string, error) {
		calls++
		switch calls {
		case 1:
			return nil, errors.New("unavailable")
		case 2:
			cancel()
		}
		return map[string]string{"id": "latest"}, nil
	}}
	for range 3 {
		if n.snapshot(ctx)["id"] != "previous" || !n.next.IsZero() {
			t.Fatal("cached failed or canceled result")
		}
	}
	if calls != 2 || n.snapshot(context.Background())["id"] != "latest" || calls != 3 {
		t.Fatal("refresh was skipped or ran with canceled context", calls)
	}
}

func TestDockerEndpointSwitchInvalidatesSnapshotAndInflightRefresh(t *testing.T) {
	var endpoint atomic.Value
	endpoint.Store("unix:///first")
	release, started := make(chan struct{}), make(chan struct{})
	names := &containerNames{
		endpoint: func() (string, error) { return endpoint.Load().(string), nil },
		read: func(ctx context.Context, host string) (map[string]string, error) {
			if host == "unix:///second" {
				close(started)
				<-release
			}
			return map[string]string{"id": host}, nil
		},
	}
	if names.snapshot(t.Context())["id"] != "unix:///first" {
		t.Fatal("initial cache missing")
	}
	endpoint.Store("unix:///second")
	done := make(chan map[string]string, 1)
	go func() { done <- names.snapshot(t.Context()) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("second endpoint reused 30s cache")
	}
	if names.snapshot(t.Context()) != nil {
		t.Error("stale cache during refresh")
	}
	endpoint.Store("unix:///third")
	if names.snapshot(t.Context())["id"] != "unix:///third" {
		t.Error("old refresh blocked the new endpoint")
	}
	close(release)
	if <-done != nil || names.snapshot(t.Context())["id"] != "unix:///third" {
		t.Fatal("previous daemon republished its snapshot")
	}
}

func TestDockerNamesUseExplicitSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_HOST", "tcp://unwanted:2375")
	t.Setenv("DOCKER_CONTEXT", "unwanted")
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(`#!/bin/sh
[ -z "$DOCKER_HOST$DOCKER_CONTEXT" ] && [ "$1 $2 $3" = "--host unix:///custom.sock ps" ] || exit 2
echo 'id training'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	names, err := readDockerNames(t.Context(), "unix:///custom.sock")
	if err != nil || names["id"] != "training" {
		t.Fatal(err, names)
	}
}
