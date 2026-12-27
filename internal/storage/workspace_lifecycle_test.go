package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"project-alpha/internal/httpapi"
)

func TestWorkspaceLifecycleCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &Handler{}
		node := &h.workspaceNode
		active, err := node.acquireLifecycle(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, _, err := h.configurePoll(ctx, "admin", workspaceRequest{Action: "poll", Interval: 5})
			result <- err
		}()
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("poll bypassed the active operation")
		}
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) || active.Err() != nil {
			t.Fatal("canceling the waiter affected the active operation", err, active.Err())
		}

		report := func(bool, error) { t.Error("unexpected launch") }
		h.Start(t.Context(), report)
		stopped := node.stopped
		h.Start(t.Context(), report)
		if stopped == nil || node.stopped != stopped {
			t.Fatal("started multiple worker loops")
		}
		synctest.Wait()
		done := make(chan struct{}, 2)
		for range 2 {
			go func() {
				h.Close()
				done <- struct{}{}
			}()
		}
		synctest.Wait()
		if active.Err() == nil || len(done) != 0 {
			t.Error("Close must cancel the active operation and wait for it")
		}
		node.releaseLifecycle()
		<-done
		<-done
		<-stopped
		h.Start(t.Context(), report)
		_, _, err = h.manageWorkspace(t.Context(), "admin", workspaceRequest{Action: "open"})
		if e, ok := err.(*httpapi.Error); !ok || e.Status != 503 || node.stopped != stopped {
			t.Fatal("closed worker admitted new work", err)
		}
	})
}

func TestCloseDuringWorkspaceLaunch(t *testing.T) {
	p, d := workspacePlatform(t)
	node := &p.api.workspaceNode
	id := strings.Repeat("c", 64)
	running := make(chan struct{})
	var removed []string
	node.run = func(ctx context.Context, args []string, timeout int) (string, error) {
		switch args[2] {
		case "run":
			close(running)
			<-ctx.Done()
			return id, nil // Docker created the container, but no helper connected.
		case "rm":
			removed = append(removed, args[4])
			return "", ctx.Err()
		}
		return d.run(ctx, args, timeout)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, _, err := p.api.manageWorkspace(ctx, "admin", workspaceRequest{Action: "open"})
		result <- err
	}()
	select {
	case <-running:
	case err := <-result:
		t.Fatal("launch failed before docker run", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	done := make(chan struct{})
	go func() {
		p.api.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not interrupt the pending helper handshake")
	}
	p.api.Close()
	if err := <-result; err == nil || node.current.Load() != nil || len(removed) != 1 || removed[0] != id {
		t.Fatal("unexpected helper after cancellation", err, removed)
	}
}
