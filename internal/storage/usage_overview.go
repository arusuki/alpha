package storage

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type usageOverview struct {
	Revision string       `json:"revision"`
	Disks    []*usageDisk `json:"disks"`
	Updated  int64        `json:"updated"`
}

type usageDisk struct {
	Filesystem
	Groups     []*usageGroup `json:"groups"`
	Pending    int           `json:"pending"`
	Gaps       int           `json:"gaps"`
	Difference int64         `json:"difference"`
	byName     map[string]*usageGroup
}

type usageGroup struct {
	Kind      string      `json:"kind"`
	Name      string      `json:"name"`
	Allocated int64       `json:"allocated"`
	Pending   int         `json:"pending"`
	Gaps      int         `json:"gaps"`
	Lines     []usageLine `json:"lines"`
}

type usageLine struct {
	Container string `json:"container,omitempty"`
	Source    int    `json:"source"`
	Name      string `json:"name"`
	Allocated int64  `json:"allocated"`
	Pending   int    `json:"pending"`
	Gaps      int    `json:"gaps"`
}

type attribution struct {
	disks  map[string]*usageDisk
	refs   map[string][]diskResource
	owners map[string]string
	member string
}

func (b *attribution) prepare(disks []Filesystem, resources []diskResource) []*usageDisk {
	result := make([]*usageDisk, 0, len(disks))
	b.disks = map[string]*usageDisk{}
	for _, d := range disks {
		view := &usageDisk{Filesystem: d, Groups: []*usageGroup{}, Difference: int64(d.Used), byName: map[string]*usageGroup{}}
		result = append(result, view)
		b.disks[d.Mount] = view
	}
	b.refs = map[string][]diskResource{}
	for _, r := range resources {
		if r.alias == "" {
			if d := b.disks[r.mount]; d != nil {
				d.Gaps++
			} else if d = b.disks["/"]; d != nil {
				d.Gaps++
			}
			continue
		}
		b.refs[r.path] = append(b.refs[r.path], r)
	}
	return result
}

func (b *attribution) identity(id string) string {
	if id == "" {
		return "Host"
	}
	if o := b.owners[id]; o != "" {
		return o
	}
	return "未归属 · " + id[:min(8, len(id))]
}

func (b *attribution) group(refs []diskResource) (kind, name string) {
	first := refs[0]
	name = b.identity(first.id)
	kind = "owner"
	if first.id == "" {
		kind = "host"
	}
	for _, r := range refs {
		if b.identity(r.id) != name {
			return "shared", "跨用户共享"
		}
	}
	if b.member != "" && kind == "owner" && first.id != b.member {
		return "others", "其他用户"
	}
	return kind, name
}

func (b *attribution) references(path string) []diskResource {
	refs := slices.Clone(b.refs[path])
	if len(refs) == 0 {
		return nil
	}
	for p := filepath.Dir(path); p != "/" && p != "."; p = filepath.Dir(p) {
		if p == refs[0].mount {
			break
		}
		for _, outer := range b.refs[p] {
			if outer.mount == refs[0].mount {
				refs = append(refs, outer)
			}
		}
	}
	return refs
}

func (b *attribution) add(refs []diskResource, bytes int64, pending, gaps int, label string) {
	if len(refs) == 0 {
		return
	}
	r := refs[0]
	disk := b.disks[r.mount]
	if disk == nil {
		return
	}
	kind, name := b.group(refs)
	key := kind + "/" + name
	g := disk.byName[key]
	if g == nil {
		g = &usageGroup{Kind: kind, Name: name, Lines: []usageLine{}}
		disk.byName[key] = g
		disk.Groups = append(disk.Groups, g)
	}
	g.Allocated += bytes
	g.Pending += pending
	g.Gaps += gaps
	disk.Pending += pending
	disk.Gaps += gaps
	disk.Difference -= bytes
	if kind == "others" {
		return
	}
	line := usageLine{Allocated: bytes, Pending: pending, Gaps: gaps, Source: -1}
	if label != "" {
		line.Name = label
	} else if kind == "host" {
		line.Name = "Docker 镜像与基础层"
	} else if kind == "shared" {
		line.Name = "共享挂载"
	} else {
		line.Name = r.kind
		if r.destination != "" {
			line.Name += " " + r.destination
		}
		if r.stopped {
			line.Name += " · 已停止"
		}
		if len(refs) > 1 {
			line.Name += " · 共享引用"
		}
		line.Source = r.source
		line.Container = r.id
	}
	if line.Container == "" {
		for i, v := range g.Lines {
			if v.Name == line.Name {
				g.Lines[i].Allocated += bytes
				g.Lines[i].Pending += pending
				g.Lines[i].Gaps += gaps
				return
			}
		}
	}
	g.Lines = append(g.Lines, line)
}

func (b *attribution) summarize(a *tallyIndex) {
	// A multiply linked file has a single accounting owner in the tree.
	// Move it into the shared group if a second owner also references it.
	deduct := map[string]int64{}
	for _, f := range a.files {
		if len(f.names) < 2 {
			continue
		}
		first := a.byAlias[f.first.root().name]
		if len(b.refs[first]) == 0 {
			continue
		}
		roots := map[string]bool{}
		var refs []diskResource
		for n := range f.names {
			path := a.byAlias[n.root().name]
			if !roots[path] && len(b.refs[path]) != 0 {
				roots[path] = true
				refs = append(refs, b.references(path)...)
			}
		}
		if kind, _ := b.group(refs); kind == "shared" {
			deduct[first] += f.bytes
			b.add(refs, f.bytes, 0, 0, "跨用户硬链接")
		}
	}
	for path := range b.refs {
		n := a.roots[path]
		if n != nil {
			b.add(b.references(path), n.bytes-deduct[path], n.pending, n.gaps, "")
		}
	}
}

func (a *tallyIndex) overview(s *workspaceSession, disks []Filesystem, owners map[string]string, member string) *usageOverview {
	b := attribution{owners: owners, member: member}
	result := &usageOverview{Revision: fmt.Sprint(a.revision), Updated: a.updated, Disks: b.prepare(disks, s.resources)}
	b.summarize(a)
	for _, d := range result.Disks {
		if s.Changed {
			d.Gaps++
		}
		slices.SortFunc(d.Groups, func(x, y *usageGroup) int {
			if x.Allocated != y.Allocated {
				if x.Allocated > y.Allocated {
					return -1
				}
				return 1
			}
			return strings.Compare(x.Name, y.Name)
		})
	}
	return result
}

func (h *Handler) diskUsage(ctx context.Context, s *workspaceSession, after, member string) (*usageOverview, map[string]string, error) {
	stale := httpapi.NewError(409, "节点挂载已更新，请重新连接")
	if s == nil {
		return nil, nil, stale
	}
	pool := &h.workspaceNode.indexes
	pool.mu.Lock()
	link := pool.link
	if link == nil || link.session != s.Session {
		pool.mu.Unlock()
		return nil, nil, stale
	}
	pool.tracking = true
	a := link.tally
	a.start(s.resources)
	wait, changed := after == fmt.Sprint(a.revision), a.changed
	pool.mu.Unlock()
	if wait {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-link.done:
			return nil, nil, stale
		case <-changed:
		case <-time.After(18 * time.Second):
		}
	}
	owners, err := platform.ContainerOwners(h.db.SQL)
	if err != nil {
		return nil, nil, err
	}
	disks := Filesystems()
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if link != pool.link {
		return nil, nil, stale
	}
	return a.overview(s, disks, owners, member), owners, nil
}

func (h *Handler) usageQuery(ctx context.Context, q workspaceRequest, member string) (int, any, error) {
	if !q.validRead() || q.Container != "" || q.Path != "" || q.Expand || q.Offset != 0 || q.Source != 0 {
		return 0, nil, httpapi.NewError(400, "整盘查询参数无效")
	}
	s := h.workspaceNode.current.Load()
	if s == nil || s.Session != q.Session {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	v, _, err := h.diskUsage(ctx, s, q.After, member)
	return 200, v, err
}
