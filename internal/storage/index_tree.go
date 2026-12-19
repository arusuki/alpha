package storage

import (
	"path/filepath"
	"slices"
	"strings"
)

type diskStat struct {
	Name            string
	Kind            string
	Inode           uint64
	Device          uint64
	Bytes, Modified int64
	Failed, Linked  bool
}

type diskBatch struct {
	Tally            []tallySample
	Dirty            []int
	Alias, Failure   string
	MoveFrom, MoveTo string
	Directory        string
	Entries          []diskStat
	Commit, Complete bool
	Response         string
	Available        uint64
	Missed           int
}

// The worker keeps one tree per mounted source. A file with multiple names
// contributes its blocks to exactly one directory at a time.
type diskEntry struct {
	parent                *diskEntry
	children              map[string]*diskEntry
	order                 []*diskEntry
	name, kind            string
	inode                 uint64
	modified, own, total  int64
	errors, pending, gaps int
	failed, expanded      bool
	revision              uint64
	observed              float64
}

type diskTree struct {
	root     *diskEntry
	files    map[uint64]*diskEntry
	links    map[uint64]map[*diskEntry]bool
	revision uint64
	at       float64
}

func newDiskTree() *diskTree {
	return &diskTree{root: &diskEntry{kind: "directory", pending: 1, children: map[string]*diskEntry{}}, files: map[uint64]*diskEntry{}, links: map[uint64]map[*diskEntry]bool{}}
}

func (t *diskTree) find(path string) *diskEntry {
	n := t.root
	if path == "" {
		return n
	}
	for part := range strings.SplitSeq(path, "/") {
		n = n.children[part]
		if n == nil || n.children == nil {
			return nil
		}
	}
	return n
}

func (t *diskTree) adjust(n *diskEntry, bytes int64, errors int) {
	for ; n != nil; n = n.parent {
		n.order = nil
		n.total += bytes
		n.errors += errors
		n.revision = t.revision
		n.observed = t.at
	}
}

func (n *diskEntry) markGaps(delta int) {
	for ; n != nil; n = n.parent {
		n.gaps += delta
	}
}

func (n *diskEntry) markPending(delta int) {
	for ; n != nil; n = n.parent {
		n.pending += delta
	}
}

func (t *diskTree) stat(n *diskEntry, s diskStat) {
	n.modified = s.Modified
	delta := 0
	if n.failed != s.Failed {
		delta = -1
		if s.Failed {
			delta = 1
		}
		n.failed = s.Failed
	}
	change := s.Bytes - n.own
	n.own = s.Bytes
	t.adjust(n, change, delta)
}

func (t *diskTree) file(n *diskEntry, s diskStat) {
	first := t.files[s.Inode]
	if first == nil {
		t.files[s.Inode] = n
		t.stat(n, s)
		return
	}
	if first != n {
		if t.links[s.Inode] == nil {
			t.links[s.Inode] = map[*diskEntry]bool{}
		}
		t.links[s.Inode][n] = true
	}
	t.stat(first, s)
	for link := range t.links[s.Inode] {
		link.modified = s.Modified
		t.adjust(link, 0, 0)
	}
}

func (t *diskTree) unlink(n *diskEntry) {
	id := n.inode
	links := t.links[id]
	if t.files[id] == n {
		delete(t.files, id)
		for next := range links {
			delete(links, next)
			t.files[id] = next
			next.own = n.own
			t.adjust(next, n.own, 0)
			break
		}
	} else {
		delete(links, n)
	}
	if len(links) == 0 {
		delete(t.links, id)
	}
}

func (t *diskTree) remove(n *diskEntry) {
	for _, child := range n.children {
		t.remove(child)
	}
	if n.kind == "file" {
		t.unlink(n)
	}
	n.parent.markPending(-n.pending)
	n.parent.markGaps(-n.gaps)
	delete(n.parent.children, n.name)
	t.adjust(n.parent, -n.total, -n.errors)
}

func (t *diskTree) move(from, to string) {
	n := t.find(from)
	parent, name := filepath.Split(to)
	destination := t.find(strings.TrimSuffix(parent, "/"))
	if n == nil || destination == nil {
		return
	}
	if old := destination.children[name]; old != nil {
		t.remove(old)
	}
	delete(n.parent.children, n.name)
	n.parent.markPending(-n.pending)
	n.parent.markGaps(-n.gaps)
	t.adjust(n.parent, -n.total, -n.errors)
	n.name, n.parent = name, destination
	destination.children[name] = n
	destination.markPending(n.pending)
	destination.markGaps(n.gaps)
	t.adjust(destination, n.total, n.errors)
}

// Report when a directory placeholder may need a background subtotal.
func (t *diskTree) apply(batch diskBatch) bool {
	if batch.MoveFrom != "" {
		t.move(batch.MoveFrom, batch.MoveTo)
		return true
	}
	parent := t.find(batch.Directory)
	if parent == nil {
		return false
	}
	if !parent.expanded && len(parent.children) == 0 {
		parent.markPending(1 - parent.pending)
		parent.markGaps(-parent.gaps)
	}
	if batch.Complete && !parent.expanded {
		parent.expanded = true
		parent.markPending(-1)
		t.adjust(parent, 0, 0)
	}
	refresh := false
	for _, s := range batch.Entries {
		if s.Name == "." {
			parent.inode = s.Inode
			t.stat(parent, s)
			continue
		}
		n := parent.children[s.Name]
		if n != nil && (n.inode != s.Inode || n.kind != s.Kind) {
			t.remove(n)
			n = nil
		}
		if s.Kind == "" {
			continue
		}
		if n == nil {
			n = &diskEntry{parent: parent, name: s.Name, inode: s.Inode, kind: s.Kind}
			if s.Kind == "directory" {
				n.children = map[string]*diskEntry{}
				n.markPending(1)
			}
			parent.children[s.Name] = n
		}
		if s.Kind == "file" {
			t.file(n, s)
		} else {
			if s.Kind == "directory" && !n.expanded {
				refresh = true
			}
			t.stat(n, s)
		}
	}
	return refresh
}

func (n *diskEntry) row() object {
	return object{"name": n.name, "kind": n.kind, "allocated": n.total, "errors": n.errors, "mtime": n.modified, "pending": n.pending, "gaps": n.gaps}
}

func (n *diskEntry) sorted() []*diskEntry {
	if n.order != nil {
		return n.order
	}
	ordered := make([]*diskEntry, 0, len(n.children))
	for _, child := range n.children {
		ordered = append(ordered, child)
	}
	slices.SortFunc(ordered, func(a, b *diskEntry) int {
		if a.total > b.total {
			return -1
		}
		if a.total < b.total {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	n.order = ordered
	return ordered
}

func (n *diskEntry) page(offset int) object {
	ordered := n.sorted()
	rows := func(entries []*diskEntry) []object {
		out := make([]object, 0, len(entries))
		for _, child := range entries {
			out = append(out, child.row())
		}
		return out
	}
	end := min(offset+100, len(ordered))
	chart := object{"entries": rows(ordered[:min(6, len(ordered))]), "allocated": n.total, "errors": n.errors, "pending": n.pending, "gaps": n.gaps, "observed_at": n.observed}
	return object{"entries": rows(ordered[min(offset, end):end]), "more": end < len(ordered), "measurement": chart, "observed_at": n.observed}
}

// Reattach only previously enumerated directories after a broken event stream.
func (n *diskEntry) expandedPaths(path string, paths []string) []string {
	for _, c := range n.children {
		if !c.expanded {
			continue
		}
		child := filepath.Join(path, c.name)
		paths = append(paths, child)
		paths = c.expandedPaths(child, paths)
	}
	return paths
}

func (n *diskEntry) setObserved(at float64) {
	n.observed = at
	for _, child := range n.children {
		if child.expanded {
			child.setObserved(at)
		}
	}
}
