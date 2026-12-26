package storage

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type diskStat struct {
	Name            string
	Kind            string
	Device, Inode   uint64
	Bytes, Modified int64
	Failed          bool
}

// The worker keeps one tree per mounted source. A file with multiple names
// contributes its blocks to exactly one directory at a time.
type diskEntry struct {
	parent                *diskEntry
	children              map[string]*diskEntry
	order                 []*diskEntry
	name, kind            string
	device, inode         uint64
	modified, own, total  int64
	errors, pending, gaps int
	failed, expanded      bool
	revision              uint64
	observed              float64
}

type diskTree struct {
	root     *diskEntry
	files    map[fileKey]*diskEntry
	links    map[fileKey]map[*diskEntry]bool
	revision uint64
	at       float64
}

func newDiskTree() *diskTree {
	return &diskTree{root: &diskEntry{kind: "directory", pending: 1, children: map[string]*diskEntry{}}, files: map[fileKey]*diskEntry{}, links: map[fileKey]map[*diskEntry]bool{}}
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
	if n.modified == s.Modified && n.failed == s.Failed && n.own == s.Bytes {
		return
	}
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
	id := fileKey{s.Device, s.Inode}
	first := t.files[id]
	if first == nil {
		t.files[id] = n
		t.stat(n, s)
		return
	}
	if first != n {
		if t.links[id] == nil {
			t.links[id] = map[*diskEntry]bool{}
		}
		t.links[id][n] = true
	}
	if first.own == s.Bytes && first.modified == s.Modified && n.modified == s.Modified {
		return
	}
	t.stat(first, s)
	for link := range t.links[id] {
		link.modified = s.Modified
		t.adjust(link, 0, 0)
	}
}

func (t *diskTree) unlink(n *diskEntry) {
	id := fileKey{n.device, n.inode}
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
	if n.kind != "directory" {
		t.unlink(n)
	}
	n.parent.markPending(-n.pending)
	n.parent.markGaps(-n.gaps)
	delete(n.parent.children, n.name)
	t.adjust(n.parent, -n.total, -n.errors)
}

// Only publish complete listings. A name absent from a successful
// enumeration is a deletion even if it never produced an event.
func (t *diskTree) replace(parent *diskEntry, entries []diskStat) {
	if !parent.expanded {
		parent.markPending(-parent.pending)
		parent.markGaps(-parent.gaps)
		parent.expanded = true
		t.adjust(parent, 0, 0)
	}
	seen := make(map[string]bool, len(entries))
	for _, s := range entries {
		if s.Name == "." {
			if parent.inode != 0 && parent.inode != s.Inode {
				for _, child := range parent.children {
					t.remove(child)
				}
			}
			parent.inode = s.Inode
			t.stat(parent, s)
			continue
		}
		seen[s.Name] = true
		t.put(parent, s)
	}
	for name, n := range parent.children {
		if !seen[name] {
			t.remove(n)
		}
	}
}

func (t *diskTree) put(parent *diskEntry, s diskStat) {
	n := parent.children[s.Name]
	if n != nil && (n.inode != s.Inode || n.device != s.Device || n.kind != s.Kind) {
		t.remove(n)
		n = nil
	}
	if n == nil {
		n = &diskEntry{parent: parent, name: s.Name, inode: s.Inode, device: s.Device, kind: s.Kind}
		if s.Kind == "directory" {
			n.children = map[string]*diskEntry{}
			n.markPending(1)
		}
		parent.children[s.Name] = n
		t.adjust(parent, 0, 0)
	}
	if s.Kind != "directory" {
		t.file(n, s)
	} else if !n.expanded && n.pending != 0 && !n.failed {
		t.stat(n, s)
	}
}

func (n *diskEntry) expandable(path string) bool {
	return n.kind == "directory" && !n.expanded && !n.failed &&
		utf8.ValidString(n.name) && len(path)+1+len(n.name) <= browserPathLimit
}

func browserName(path, name, kind string) (string, string) {
	if !utf8.ValidString(name) {
		return strconv.QuoteToASCII(name), "unavailable"
	}
	if kind == "directory" && len(path)+1+len(name) > browserPathLimit {
		return name, "unavailable"
	}
	return name, kind
}

func (n *diskEntry) row(path string) object {
	name, kind := browserName(path, n.name, n.kind)
	return object{"name": name, "kind": kind, "allocated": n.total, "errors": n.errors, "mtime": n.modified, "pending": n.pending, "gaps": n.gaps}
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

func (n *diskEntry) page(path string, offset int) object {
	ordered := n.sorted()
	rows := func(entries []*diskEntry) []object {
		out := make([]object, 0, len(entries))
		for _, child := range entries {
			out = append(out, child.row(path))
		}
		return out
	}
	end := min(offset+100, len(ordered))
	chart := object{"entries": rows(ordered[:min(6, len(ordered))]), "allocated": n.total, "errors": n.errors, "pending": n.pending, "gaps": n.gaps, "observed_at": n.observed}
	return object{"entries": rows(ordered[min(offset, end):end]), "more": end < len(ordered), "measurement": chart, "observed_at": n.observed}
}

// Restore only previously enumerated directories after a reconnect.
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
