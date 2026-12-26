package containers

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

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
