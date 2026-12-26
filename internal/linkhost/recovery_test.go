package linkhost

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	link "project-alpha/internal/interconnect"
)

func TestApplyRequiresExactInterruptedRevision(t *testing.T) {
	c := link.Config{Protocol: link.Protocol, Node: strings.Repeat("a", 32), Revision: 3, Pool: netip.MustParsePrefix("10.240.0.0/16"), Subnet: netip.MustParsePrefix("10.240.0.0/24")}
	h := host{exec: hostExec{install: installation{Worker: c.Node}}, state: ledger{Revision: 2, Pending: c}}
	for _, tc := range []struct {
		revision int64
		subnet   string
		valid    bool
	}{
		{2, "10.240.0.0/24", false},
		{3, "10.240.1.0/24", false},
		{3, "10.240.0.0/24", true},
		{4, "10.240.1.0/24", true},
		{4, "10.241.0.0/24", false},
	} {
		req := link.Request{Operation: "apply", Config: c}
		req.Config.Revision = tc.revision
		req.Config.Subnet = netip.MustParsePrefix(tc.subnet)
		if err := h.validateRequest(req); (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestRoutesFollowRunningEndpointsAndEnabledConnections(t *testing.T) {
	a := link.Endpoint{Ref: link.Ref{Node: "a", Container: "one"}, IP: netip.MustParseAddr("10.240.0.2")}
	b := link.Endpoint{Ref: link.Ref{Node: "a", Container: "two"}, IP: netip.MustParseAddr("10.240.0.6")}
	peer := link.Endpoint{Ref: link.Ref{Node: "b", Container: "one"}, IP: netip.MustParseAddr("10.240.1.2"), Internal: netip.MustParseAddr("192.0.2.2")}
	c := link.Config{Node: a.Node, Endpoints: []link.Endpoint{a, b, peer}, Connections: []link.Connection{
		{A: a.Ref, B: b.Ref, Enabled: true}, {A: a.Ref, B: peer.Ref, Enabled: true}, {A: peer.Ref, B: a.Ref, Enabled: true}, {A: b.Ref, B: peer.Ref, Enabled: false},
	}}
	devs := map[string]string{"one": "eth1", "two": "eth2"}
	live := liveConfig(c, c.Endpoints[:1])
	if !slices.Equal(live.Endpoints, []link.Endpoint{a, peer}) || len(live.Connections) != 2 || c.Endpoints[1] != b {
		t.Fatal("stopped endpoint or disabled grant leaked into live config", live, c)
	}
	want := []ownedRoute{
		{"one", "10.240.1.2", "10.240.0.1", "eth1", "10.240.0.2"},
		{"", "10.240.1.2", "192.0.2.2", "lan0", ""},
	}
	if got := plannedRoutes(live, devs, "lan0"); !slices.Equal(got, want) {
		t.Fatal("wrong next hop or duplicate reverse route", got)
	}
	if got := plannedRoutes(liveConfig(c, nil), devs, "lan0"); len(got) != 0 {
		t.Fatal("retained route after all local endpoints stopped", got)
	}
	if got := plannedRoutes(liveConfig(c, c.Local()), devs, "lan0"); len(got) != 4 || got[1].Container != "two" || got[1].Dev != "eth2" {
		t.Fatal("missing local return route", got)
	}
}
