package containers

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	link "project-alpha/internal/interconnect"
	"project-alpha/internal/platform"
)

func TestReadLinkIdentity(t *testing.T) {
	h, d, _ := fixture(t)
	adopt(t, h)
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	r := records[0]
	got, err := platform.ReadLinkIdentity(h.db.SQL, d.c.ID)
	if err != nil || got != (platform.LinkIdentity{Owner: r.Owner, Endpoint: r.Endpoint, Daemon: r.Daemon, Network: r.Spec.Network, Fingerprint: r.Fingerprint}) {
		t.Fatal(got, err)
	}
	if _, err := platform.ReadLinkIdentity(h.db.SQL, "missing"); err == nil {
		t.Fatal("missing container accepted")
	}
}

func TestInterconnectDurableIntentAndIdentity(t *testing.T) {
	h, d, _ := fixture(t)
	adopt(t, h)
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil || len(records) != 1 {
		t.Fatal(records, err)
	}
	id := strings.Repeat("b", 32)
	e := link.Endpoint{Ref: link.Ref{Node: id, Container: d.c.ID}, Name: "alice", Owner: records[0].Owner, IP: netip.MustParseAddr("10.240.0.2"), Internal: netip.MustParseAddr("192.0.2.1")}
	c := link.Config{Protocol: link.Protocol, Node: id, Revision: 1, Pool: netip.MustParsePrefix("10.240.0.0/16"), Subnet: netip.MustParsePrefix("10.240.0.0/24"), Internal: e.Internal, Endpoints: []link.Endpoint{e}}
	// Interrupt the helper after the durable intent and claims have been committed.
	interrupted := errors.New("interrupted")
	var guards int
	h.links.helper = func(ctx context.Context, req link.Request) (link.Status, error) {
		if req.Operation == "guard" {
			guards++
			return link.Status{Protocol: link.Protocol}, nil
		}
		var pending bool
		if err := h.db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM link_operations WHERE result='pending') AND EXISTS(SELECT 1 FROM link_claims WHERE container=?)", e.Container).Scan(&pending); err != nil || !pending {
			t.Fatal(pending, err)
		}
		return link.Status{}, interrupted
	}
	if _, err := h.links.apply(context.Background(), c, "admin"); !errors.Is(err, interrupted) || guards != 1 {
		t.Fatal(err, guards)
	}
	if err := CheckLinkRemoval(h.db.SQL); err == nil {
		t.Fatal("allowed removal during interrupted apply")
	}
	if _, err := h.db.SQL.Exec("UPDATE owners SET owner='another'"); err == nil {
		t.Fatal("transferred a pending endpoint")
	}
	if _, err := h.db.SQL.Exec("DELETE FROM container_records"); err == nil {
		t.Fatal("released a pending endpoint")
	}
	recovered := NewHandler(h.db)
	recovered.docker.run = d.run
	recovered.links.helper = func(_ context.Context, r link.Request) (link.Status, error) {
		return link.Status{Protocol: link.Protocol, Applied: r.Config.Revision}, nil
	}
	recovered.links.restoreLinks(context.Background(), "", "", "startup")
	var applied int64
	if err := h.db.SQL.QueryRow("SELECT applied FROM link_local").Scan(&applied); err != nil || applied != 1 {
		t.Fatal(applied, err)
	}
	if err := CheckLinkRemoval(h.db.SQL); err == nil {
		t.Fatal("allowed removal with an applied claim")
	}
	other := c
	other.Endpoints = nil
	if _, err := recovered.links.apply(context.Background(), other, "admin"); err == nil {
		t.Fatal("different payload accepted under same version")
	}
	other.Revision++
	if _, err := recovered.links.apply(context.Background(), other, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := recovered.links.apply(context.Background(), c, "admin"); err == nil {
		t.Fatal("stale grant restored")
	}
	if err := CheckLinkRemoval(h.db.SQL); err != nil {
		t.Fatal("completed withdrawal did not release installation", err)
	}
	if _, err := h.db.SQL.Exec("UPDATE owners SET owner='another'"); err != nil {
		t.Fatal("claim not released", err)
	}
}

func TestCheckLinkRemovalRequiresConfirmedWorkerState(t *testing.T) {
	h, _, _ := fixture(t)
	for _, stmt := range []string{"UPDATE link_local SET desired=1", "DELETE FROM link_local"} {
		if _, err := h.db.SQL.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		if err := CheckLinkRemoval(h.db.SQL); err == nil {
			t.Fatal("allowed removal without confirmed state", stmt)
		}
	}
}

func TestWatchLinksReconnectsAfterOversizedEventAndEOF(t *testing.T) {
	h, _, cfg := fixture(t)
	h.links.helper = func(context.Context, link.Request) (link.Status, error) {
		return link.Status{}, errors.New("pending")
	}
	c := link.Config{Protocol: link.Protocol, Node: strings.Repeat("a", 32), Revision: 1, Pool: netip.MustParsePrefix("10.240.0.0/16"), Subnet: netip.MustParsePrefix("10.240.0.0/24")}
	if _, err := h.links.apply(t.Context(), c, "admin"); err == nil || err.Error() != "pending" {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "invalid")
	t.Setenv("DOCKER_CONTEXT", "invalid")
	t.Setenv("EXPECTED_HOST", cfg.Endpoint)
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	script := `#!/bin/sh
test -z "${DOCKER_HOST+x}${DOCKER_CONTEXT+x}" || exit 1
test "$1" = --host && test "$2" = "$EXPECTED_HOST" && test "$3" = events || exit 2
printf x >>"$CALLS"
case "$(cat "$CALLS")" in
 x) head -c 1100000 /dev/zero; exec sleep 30 ;;
 xx) exit 0 ;;
 *) exec sleep 30 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.WatchLinks(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	for {
		data, _ := os.ReadFile(os.Getenv("CALLS"))
		if len(data) >= 3 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wanted three clean subscriptions, got %d", len(data))
		case <-time.After(20 * time.Millisecond):
		}
	}
}
