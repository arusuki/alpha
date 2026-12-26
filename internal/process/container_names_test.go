package process

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
)

func TestContainerNamesAndRefresh(t *testing.T) {
	full := strings.Repeat("a", 64)
	calls := 0
	values := map[string]string{full: "training-worker"}
	var readErr error
	names := &containerNames{read: func(context.Context) (map[string]string, error) {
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
	n := &containerNames{values: map[string]string{"id": "old"}, read: func(ctx context.Context) (map[string]string, error) {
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
	n := &containerNames{values: map[string]string{"id": "previous"}, read: func(context.Context) (map[string]string, error) {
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
