package storage

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type usageOverview struct {
	Poll     *pollStatus  `json:"poll,omitempty"`
	Revision string       `json:"revision"`
	Disks    []*usageDisk `json:"disks"`
	Updated  int64        `json:"updated"`
}

type usageDisk struct {
	Filesystem
	Groups              []*usageGroup  `json:"groups"`
	Pending             int            `json:"pending"`
	Gaps                int            `json:"gaps"`
	Difference          int64          `json:"difference"`
	Missing             int            `json:"missing,omitempty"`
	Unavailable         []string       `json:"unavailable,omitempty"`
	GapReasons          map[string]int `json:"gap_reasons,omitempty"`
	VanishedDirectories int            `json:"vanished_directories,omitempty"`
	byName              map[string]*usageGroup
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
			d := b.disks[r.mount]
			if d == nil {
				d = b.disks["/"]
			}
			if d != nil {
				d.unmounted(r, b.member == "")
			}
			continue
		}
		b.refs[r.path] = append(b.refs[r.path], r)
	}
	return result
}

func (d *usageDisk) addReason(reason string, count int) {
	if d.GapReasons == nil {
		d.GapReasons = make(map[string]int)
	}
	d.GapReasons[reason] += count
}

func (d *usageDisk) coverage(lane *scanLane) {
	d.VanishedDirectories += lane.vanished
	for i, count := range lane.issues {
		if count > 0 {
			d.addReason(scanReasons[i], count)
		}
	}
}

func (d *usageDisk) unmounted(r diskResource, admin bool) {
	if r.missing {
		d.Missing++
		return
	}
	d.Gaps++
	if !admin {
		return
	}
	if r.issue == scanOK {
		r.issue = scanMount
	}
	d.addReason(scanReasons[r.issue], 1)
	if r.kind == resourceHostPath {
		d.Unavailable = append(d.Unavailable, r.kind.label()+" · "+r.charge.name)
	} else if r.id != "" {
		d.Unavailable = append(d.Unavailable, r.kind.label()+" · "+r.id[:min(8, len(r.id))])
	}
}

type sourceGroup struct{ kind, name string }

func (b *attribution) identity(r diskResource) sourceGroup {
	if owner := b.owners[r.id]; r.id != "" && owner != "" {
		return sourceGroup{"owner", owner}
	}
	if r.charge.name != "" && r.charge.kind != "host" {
		return r.charge
	}
	if r.id == "" || r.charge.kind == "host" {
		return sourceGroup{"host", "Host"}
	}
	return sourceGroup{"owner", "未归属 · " + r.id[:min(8, len(r.id))]}
}

func (b *attribution) group(refs []diskResource) sourceGroup {
	group := b.identity(refs[0])
	for _, r := range refs[1:] {
		if b.identity(r) != group {
			return sourceGroup{"shared", "跨用户共享"}
		}
	}
	return group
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
			if outer.mount == refs[0].mount && outer.kind != resourceHostPath {
				refs = append(refs, outer)
			}
		}
	}
	return refs
}

func (b *attribution) add(refs []diskResource, group sourceGroup, bytes int64, pending, gaps int, label string) {
	r := refs[0]
	disk := b.disks[r.mount]
	if disk == nil {
		return
	}
	kind, name := group.kind, group.name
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
	if b.member != "" && (kind != "owner" || r.id != b.member) {
		if kind != "owner" || b.owners[b.member] != name {
			return
		}
		label = "其他计量来源"
	}
	line := usageLine{Allocated: bytes, Pending: pending, Gaps: gaps, Source: -1}
	switch {
	case label != "":
		line.Name = label
	case kind == "shared":
		line.Name = "共享挂载"
	case kind == "host" && r.charge.kind == "host":
		line.Name = r.charge.name
	case kind == "host":
		line.Name = "Docker 镜像与基础层"
	default:
		line = r.describe(line, len(refs))
	}
	g.addLine(line)
}

func (r diskResource) describe(line usageLine, references int) usageLine {
	line.Name, line.Source, line.Container = r.kind.label(), r.source, r.id
	if r.destination != "" {
		line.Name += " " + r.destination
	}
	if r.stopped {
		line.Name += " · 已停止"
	}
	if references > 1 {
		line.Name += " · 共享引用"
	}
	return line
}

func (g *usageGroup) addLine(line usageLine) {
	if line.Container == "" {
		for i, v := range g.Lines {
			if v.Container == "" && v.Name == line.Name {
				g.Lines[i].Allocated += line.Allocated
				g.Lines[i].Pending += line.Pending
				g.Lines[i].Gaps += line.Gaps
				return
			}
		}
	}
	g.Lines = append(g.Lines, line)
}

// Cache only physical credits. Each viewer's permissions apply afterwards.
type linkCharges struct {
	groups map[*scanLane]sourceGroup
	shared map[*scanLane]int64
}

func (c *linkCharges) sharedBytes(files map[fileKey]*usageLink, groups map[*scanLane]sourceGroup) map[*scanLane]int64 {
	if c.shared != nil && maps.Equal(c.groups, groups) {
		return c.shared
	}
	shared := map[*scanLane]int64{}
	for _, f := range files {
		if len(f.names) < 2 {
			continue
		}
		first := f.first.lane
		group := groups[first]
		for n := range f.names {
			if group.kind == "shared" || groups[n.lane] != group {
				shared[first] += f.bytes
				break
			}
		}
	}
	c.groups, c.shared = groups, shared
	return shared
}

func (b *attribution) summarize(a *tallyIndex) {
	groups := make(map[*scanLane]sourceGroup, len(b.refs))
	sources := make(map[*usageDir][]diskResource, len(b.refs))
	for path := range b.refs {
		if n := a.roots[path]; n != nil {
			sources[n] = b.references(path)
			groups[n.lane] = b.group(sources[n])
		}
	}
	shared := a.charges.sharedBytes(a.files, groups)
	for n, refs := range sources {
		if b.member == "" && (n.gaps != 0 || n.lane.vanished != 0) {
			if disk := b.disks[refs[0].mount]; disk != nil {
				disk.coverage(n.lane)
			}
		}
		deduct := shared[n.lane]
		if deduct != 0 {
			b.add(refs, sourceGroup{"shared", "跨用户共享"}, deduct, 0, 0, "跨用户硬链接")
		}
		b.add(refs, groups[n.lane], n.bytes-deduct, n.pending, n.gaps, "")
	}
}

func (a *tallyIndex) overview(s *workspaceSession, disks []Filesystem, owners map[string]string, member string) *usageOverview {
	b := attribution{owners: owners, member: member}
	result := &usageOverview{Revision: fmt.Sprint(a.revision), Updated: a.updated, Disks: b.prepare(disks, s.resources)}
	if member == "" {
		result.Poll = a.pollStatus(time.Now())
	}
	b.summarize(a)
	for _, d := range result.Disks {
		if s.Changed {
			d.Gaps++
			if member == "" {
				d.addReason("changed", 1)
			}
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
	if err := s.check(ctx); err != nil {
		return nil, nil, err
	}
	owners, err := platform.ContainerOwners(ctx, h.db.SQL)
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
	if !q.validRead() || q.Container != "" || q.Path != "" || q.Expand || q.Refresh || q.Offset != 0 || q.Source != 0 {
		return 0, nil, httpapi.NewError(400, "整盘查询参数无效")
	}
	s := h.workspaceNode.current.Load()
	if s == nil || s.Session != q.Session {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	v, _, err := h.diskUsage(ctx, s, q.After, member)
	return 200, v, err
}
