package storage

import (
	"encoding/json"
	"os"
	"testing"
)

func TestStorageUsageTotals(t *testing.T) {
	raw, err := os.ReadFile("../../tests/fixtures/snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err = json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	u := buildUsage(&s)
	const gib = 1 << 30
	if u.Shared != 696*gib || u.CrossOwner != u.Shared || u.Unrelated != 8*gib || u.Exclusive+u.Shared+u.Unrelated != s.Tree.Allocated {
		t.Fatalf("invalid totals: %+v", u)
	}
	for owner, want := range map[string]int64{"yuuka": 96 * gib, "lin": 48 * gib} {
		if got := u.Owners[owner].Bytes; got < want-2 || got > want+2 {
			t.Fatalf("%s owns %d bytes, want %d", owner, got, want)
		}
	}
}

func TestSharedSubdirectoryOwnership(t *testing.T) {
	child := &Node{Path: "/data/models", Kind: "directory", Allocated: 60}
	parent := &Node{Path: "/data", Kind: "directory", Allocated: 100, Children: []*Node{child}}
	s := Snapshot{
		Tree:      &Node{Path: "@root", Kind: "root", Allocated: 100, Children: []*Node{parent}},
		Resources: []Resource{{Path: parent.Path, Containers: []string{"a"}}, {Path: child.Path, Containers: []string{"b", "b"}}},
	}
	for _, tc := range []struct {
		a, b  string
		cross int64
	}{{"alice", "bob", 60}, {"alice", "alice", 0}, {"未标注", " ", 60}} {
		s.Containers = []Container{{ID: "a", Owner: tc.a}, {ID: "b", Owner: tc.b}}
		u := buildUsage(&s)
		if u.Exclusive != 40 || u.Shared != 60 || u.CrossOwner != tc.cross || u.Owners[ownerName(s.Containers[0])].Bytes != 100-tc.cross {
			t.Fatalf("invalid allocation for %q and %q: %+v", tc.a, tc.b, u)
		}
	}
}
