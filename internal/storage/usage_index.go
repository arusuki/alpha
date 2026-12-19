package storage

import (
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The worker retains one subtotal per directory. Detailed file rows are
// materialized only in the separate, on-demand directory browser.
type usageDir struct {
	parent                   *usageDir
	name                     string
	children                 map[string]*usageDir
	inode                    uint64
	own, bytes               int64
	pending, gaps            int
	watch                    int
	links                    map[fileKey]int64
	ready, queued, dead, gap bool
}

func (n *usageDir) root() *usageDir {
	for n.parent != nil {
		n = n.parent
	}
	return n
}

func (n *usageDir) location() tallyPath {
	var parts []string
	for n.parent != nil {
		parts = append(parts, n.name)
		n = n.parent
	}
	slices.Reverse(parts)
	return tallyPath{Alias: n.name, Path: strings.Join(parts, "/")}
}

func (n *usageDir) adjust(bytes int64, pending, gaps int) {
	for ; n != nil; n = n.parent {
		n.bytes += bytes
		n.pending += pending
		n.gaps += gaps
	}
}

type usageLink struct {
	first *usageDir
	names map[*usageDir]bool
	bytes int64
}

type tallyIndex struct {
	roots                 map[string]*usageDir
	exclude               map[string][]string
	byAlias               map[string]string
	immutable             map[string]bool
	watched               map[int]map[*usageDir]bool
	affected              map[*usageDir]bool
	files                 map[fileKey]*usageLink
	queue, urgent, flight []*usageDir
	retire                []int
	wake                  chan struct{}
	revision              uint64
	changed               chan struct{}
	active                bool
	updated               int64
}

func newTally() *tallyIndex {
	return &tallyIndex{
		roots: map[string]*usageDir{}, byAlias: map[string]string{},
		watched: map[int]map[*usageDir]bool{}, files: map[fileKey]*usageLink{},
		affected: map[*usageDir]bool{}, wake: make(chan struct{}, 1), changed: make(chan struct{}),
	}
}

func (a *tallyIndex) signal() {
	close(a.changed)
	a.changed = make(chan struct{})
	a.revision++
	a.updated = time.Now().Unix()
}

func (a *tallyIndex) kick() {
	if len(a.flight) == 0 && (len(a.queue) > 0 || len(a.urgent) > 0 || len(a.retire) > 0) {
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
}

func (a *tallyIndex) add(parent *usageDir, name string, ino uint64) *usageDir {
	n := &usageDir{parent: parent, name: name, watch: -1, inode: ino, queued: true}
	n.adjust(0, 1, 0)
	a.queue = append(a.queue, n)
	return n
}

func (a *tallyIndex) addRoot(path, alias string) {
	if alias == "" || a.roots[path] != nil {
		return
	}
	a.roots[path] = a.add(nil, alias, 0)
	a.byAlias[alias] = path
	a.kick()
}

func (a *tallyIndex) start(resources []diskResource) {
	if a.active {
		return
	}
	a.active = true
	a.immutable = map[string]bool{}
	a.exclude = map[string][]string{}
	for _, r := range resources {
		if r.id != "" {
			a.addRoot(r.path, r.alias)
		}
	}
	for _, r := range resources {
		if r.id == "" {
			a.addRoot(r.path, r.alias)
			a.immutable[r.alias] = true
		}
	}
	for path := range a.roots {
		p := filepath.Dir(path)
		a.exclude[p] = append(a.exclude[p], filepath.Base(path))
	}
}

func (a *tallyIndex) invalidate(ids []int) {
	for _, id := range ids {
		for n := range a.watched[id] {
			if !n.queued {
				n.queued = true
				a.urgent = append(a.urgent, n)
			}
		}
	}
	a.kick()
}

// Breadth first, with a single bounded batch in flight per worker.
// Reserve half of each batch for unfinished traversal under sustained writes.
func (a *tallyIndex) next() *tallyRequest {
	if len(a.flight) != 0 {
		return nil
	}
	r := &tallyRequest{}
	for _, wd := range a.retire {
		if len(a.watched[wd]) == 0 {
			r.Retire = append(r.Retire, wd)
		}
	}
	a.retire = nil
	for len(r.Paths) < 16 && (len(a.urgent) > 0 || len(a.queue) > 0) {
		q := &a.urgent
		if len(*q) == 0 || len(r.Paths) >= 8 && len(a.queue) > 0 {
			q = &a.queue
		}
		n := (*q)[0]
		(*q)[0] = nil
		*q = (*q)[1:]
		if n.dead {
			continue
		}
		n.queued = false
		a.flight = append(a.flight, n)
		p := n.location()
		p.Immutable = a.immutable[p.Alias]
		p.Previous = n.watch
		p.Skip = a.exclude[filepath.Join(a.byAlias[p.Alias], p.Path)]
		r.Paths = append(r.Paths, p)
	}
	if len(r.Paths) == 0 && len(r.Retire) == 0 {
		return nil
	}
	return r
}

func (a *tallyIndex) watch(n *usageDir, wd int) {
	if n.watch == wd {
		return
	}
	if n.watch >= 0 {
		owners := a.watched[n.watch]
		delete(owners, n)
		if len(owners) == 0 {
			a.retire = append(a.retire, n.watch)
			delete(a.watched, n.watch)
		}
	}
	n.watch = wd
	if wd >= 0 {
		if a.watched[wd] == nil {
			a.watched[wd] = map[*usageDir]bool{}
		}
		a.watched[wd][n] = true
	}
}

func (a *tallyIndex) linkFiles(n *usageDir, links map[fileKey]int64) {
	for id := range n.links {
		if _, keep := links[id]; keep {
			continue
		}
		f := a.files[id]
		delete(f.names, n)
		if f.first == n {
			n.adjust(-f.bytes, 0, 0)
			delete(a.files, id)
			for other := range f.names {
				f.first = other
				other.adjust(f.bytes, 0, 0)
				a.affected[other] = true
				a.files[id] = f
				break
			}
		}
	}
	for id, bytes := range links {
		f := a.files[id]
		if f == nil {
			f = &usageLink{first: n, names: map[*usageDir]bool{}}
			a.files[id] = f
		}
		f.names[n] = true
		if bytes != f.bytes {
			f.first.adjust(bytes-f.bytes, 0, 0)
			a.affected[f.first] = true
			f.bytes = bytes
		}
	}
	n.links = links
}

func (a *tallyIndex) remove(n *usageDir) {
	n.dead = true
	for _, child := range n.children {
		a.remove(child)
	}
	a.watch(n, -1)
	a.linkFiles(n, nil)
	n.parent.adjust(-n.bytes, -n.pending, -n.gaps)
	delete(n.parent.children, n.name)
}

func (a *tallyIndex) update(n *usageDir, s tallySample) {
	if n.dead {
		return
	}
	a.affected[n] = true
	a.watch(n, s.Watch)
	if !n.ready {
		n.adjust(0, -1, 0)
		n.ready = true
	}
	if gap := s.Failed || s.Watch == -1; gap != n.gap {
		n.gap = gap
		if gap {
			n.adjust(0, 0, 1)
		} else {
			n.adjust(0, 0, -1)
		}
	}
	n.adjust(s.Direct-n.own, 0, 0)
	n.own = s.Direct
	a.linkFiles(n, s.Links)
	for name, child := range n.children {
		if s.Dirs[name] != child.inode {
			a.remove(child)
		}
	}
	if len(s.Dirs) == 0 {
		return
	}
	loc := n.location()
	base := filepath.Join(a.byAlias[loc.Alias], loc.Path)
	for name, ino := range s.Dirs {
		if n.children[name] != nil || a.roots[filepath.Join(base, name)] != nil {
			continue
		}
		if n.children == nil {
			n.children = map[string]*usageDir{}
		}
		n.children[name] = a.add(n, name, ino)
	}
}

func (a *tallyIndex) complete(samples []tallySample) bool {
	if len(a.flight) != len(samples) {
		return false
	}
	for i, n := range a.flight {
		a.update(n, samples[i])
	}
	a.flight = nil
	a.signal()
	a.kick()
	return true
}

// Reuse watches that were added by a later interactive drill-down.
func (a *tallyIndex) foreground(u *usageDir, entry *diskEntry) {
	if entry == nil || !entry.expanded || u.gaps == 0 {
		return
	}
	if u.watch == -1 && !u.queued && u.ready {
		u.queued = true
		a.urgent = append(a.urgent, u)
	}
	for name, dir := range u.children {
		a.foreground(dir, entry.children[name])
	}
}
