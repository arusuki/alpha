package storage

import "testing"

func TestHostUsageSeparatesContainerClaims(t *testing.T) {
	host := &Node{Name: "host", Path: "/srv/host", Kind: "file", Allocated: 60}
	container := &Node{Name: "container", Path: "/srv/container", Kind: "directory", Allocated: 40}
	unknown := &Node{Name: "unknown", Path: "/srv/unknown", Kind: "file", Allocated: 20}
	empty := &Node{Name: "empty", Path: "/srv/empty", Kind: "directory", Allocated: 0}
	shared := &Node{Name: "srv", Path: "/srv", Kind: "directory", Allocated: 120, Children: []*Node{host, container, unknown, empty}}
	root := &Node{Name: "/", Path: "@root", Kind: "root", Allocated: 120, Children: []*Node{shared}}
	snapshot := &Snapshot{Tree: root, Containers: []Container{{ID: "known"}}, Resources: []Resource{
		{Path: container.Path, Containers: []string{"known"}},
		{Path: empty.Path, Containers: []string{"known"}},
		{Path: unknown.Path, Containers: []string{"missing"}},
	}}
	u := buildUsage(snapshot)
	if u.HostAllocated[shared.Path] != 80 || u.Exclusive != 40 || u.Unrelated != 80 {
		t.Fatalf("host/container accounting differs from unrelated: host=%d container=%d unrelated=%d", u.HostAllocated[shared.Path], u.Exclusive, u.Unrelated)
	}
}

func TestContainerAliasTransfersClaimToTarget(t *testing.T) {
	target := &Node{Path: "/target", Kind: "file", Allocated: 64}
	alias := &Node{Path: "/alias", Kind: "reference", Reference: target.Path}
	s := &Snapshot{Tree: &Node{Path: "@root", Kind: "root", Allocated: 64, Children: []*Node{target, alias}}, Containers: []Container{{ID: "known"}}, Resources: []Resource{{Path: alias.Path, Containers: []string{"known"}}}}
	u := buildUsage(s)
	if u.HostAllocated[target.Path] != 0 || u.Exclusive != 64 {
		t.Fatal("container alias did not transfer ownership to its target")
	}
}
