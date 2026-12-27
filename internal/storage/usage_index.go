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
	parent        *usageDir
	name          string
	children      map[string]*usageDir
	inode         uint64
	own, bytes    int64
	pending, gaps int
	lane          *scanLane
	links         map[fileKey]int64
	issue         scanIssue
	ready, dead   bool
}

func (n *usageDir) root() *usageDir {
	for n.parent != nil {
		n = n.parent
	}
	return n
}

func (n *usageDir) location() tallyPath {
	var local [16]string
	parts := local[:0]
	for n.parent != nil {
		parts = append(parts, n.name)
		n = n.parent
	}
	slices.Reverse(parts)
	return tallyPath{Alias: n.name, Path: strings.Join(parts, "/")}
}

func (n *usageDir) adjust(bytes int64, pending, gaps int) {
	if bytes == 0 && pending == 0 && gaps == 0 {
		return
	}
	n.lane.mark()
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
	roots    map[string]*usageDir
	exclude  map[string][]string
	byAlias  map[string]string
	files    map[fileKey]*usageLink
	charges  linkCharges
	lanes    []*scanLane
	slots    [cursorCount]*scanJob
	partials [cursorCount]tallySample
	cursor   int
	views    []*mountIndex
	viewTurn int
	sent     time.Time
	pause    time.Duration
	cycle    pollCycle
	flight   []int
	turn     int
	wake     chan struct{}
	revision uint64
	changed  chan struct{}
	active   bool
	updated  int64
}

func newTally() *tallyIndex {
	return &tallyIndex{pause: scanPause, roots: map[string]*usageDir{}, byAlias: map[string]string{}, files: map[fileKey]*usageLink{}, cycle: pollCycle{interval: defaultPoll}, wake: make(chan struct{}, 1), changed: make(chan struct{})}
}

func (a *tallyIndex) signal() {
	close(a.changed)
	a.changed = make(chan struct{})
	a.revision++
	a.updated = time.Now().Unix()
}

func (a *tallyIndex) kick() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *tallyIndex) add(parent *usageDir, name string, ino uint64) *usageDir {
	n := &usageDir{parent: parent, name: name, inode: ino}
	if parent == nil {
		n.lane = &scanLane{files: a.files}
		a.lanes = append(a.lanes, n.lane)
	} else {
		n.lane = parent.lane
	}
	n.adjust(0, 1, 0)
	n.lane.queue = append(n.lane.queue, n)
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

// Merged roots and whole-device browser views must never claim blocks
// from the physical ownership table.
func (a *tallyIndex) addBrowserRoot(path, alias string) {
	if a.roots[path] != nil {
		return
	}
	a.addRoot(path, alias)
	a.roots[path].lane.files = map[fileKey]*usageLink{}
	a.roots[path].lane.browser = true
}

func (a *tallyIndex) start(resources []diskResource) {
	if a.active {
		return
	}
	a.active = true

	a.exclude = map[string][]string{}
	for _, r := range resources {
		if r.id != "" {
			a.addRoot(r.path, r.alias)
		}
	}
	for _, r := range resources {
		if r.kind == resourceHostPath && r.alias == "" && a.roots[r.path] == nil {
			parent := filepath.Dir(r.path)
			a.exclude[parent] = append(a.exclude[parent], filepath.Base(r.path))
		}
		if r.id == "" && r.alias != "" && a.roots[r.path] == nil {
			a.addRoot(r.path, r.alias)
			a.roots[r.path].lane.image = r.kind == resourceImageLayer
		}
		if r.alias != "" && r.object != (fileKey{}) {
			object := r.object
			a.roots[r.path].lane.object = &object
		}
	}
	a.cycle.begin(time.Now())
	if len(a.roots) == 0 {
		a.finishPass(time.Now())
		a.kick()
	}
	for path := range a.roots {
		p := filepath.Dir(path)
		a.exclude[p] = append(a.exclude[p], filepath.Base(path))
	}
}

func (a *tallyIndex) linkFiles(n *usageDir, links map[fileKey]int64) {
	for id := range n.links {
		if _, keep := links[id]; keep {
			continue
		}
		f := n.lane.files[id]
		delete(f.names, n)
		a.charges.shared = nil
		n.lane.mark()
		if f.first == n {
			n.adjust(-f.bytes, 0, 0)
			delete(n.lane.files, id)
			for other := range f.names {
				f.first = other
				other.adjust(f.bytes, 0, 0)
				n.lane.files[id] = f
				break
			}
		}
	}
	for id, bytes := range links {
		f := n.lane.files[id]
		if f == nil {
			f = &usageLink{first: n, names: map[*usageDir]bool{}}
			n.lane.files[id] = f
		}
		if !f.names[n] || f.bytes != bytes {
			a.charges.shared = nil
			n.lane.mark()
		}
		f.names[n] = true
		if f.bytes != bytes {
			for other := range f.names {
				other.lane.mark()
			}
		}
		f.first.adjust(bytes-f.bytes, 0, 0)
		f.bytes = bytes
	}
	n.links = links
}

func (n *usageDir) setIssue(issue scanIssue) {
	if n.issue == issue {
		return
	}
	delta := 0
	if n.issue != scanOK {
		n.lane.issues[n.issue]--
		delta--
	}
	if issue != scanOK {
		n.lane.issues[issue]++
		delta++
	}
	n.issue = issue
	if delta == 0 {
		n.lane.mark()
	} else {
		n.adjust(0, 0, delta)
	}
}

func (a *tallyIndex) remove(n *usageDir) {
	n.dead = true
	n.setIssue(scanOK)
	for _, child := range n.children {
		a.remove(child)
	}

	a.linkFiles(n, nil)
	n.parent.adjust(-n.bytes, -n.pending, -n.gaps)
	delete(n.parent.children, n.name)
}

func (a *tallyIndex) update(n *usageDir, s tallySample) {
	if n.dead {
		return
	}

	if s.Issue == scanGone {
		if n.parent != nil {
			n.lane.vanished++
			n.lane.mark()
			a.remove(n)
			return
		}
		s.Issue = scanMount
	}
	if !n.ready {
		n.adjust(0, -1, 0)
		n.ready = true
	}
	n.setIssue(s.Issue)
	if s.Issue != scanOK {
		return
	}
	replaced := s.Inode != 0 && n.inode != s.Inode
	if replaced {
		n.inode = s.Inode
	}
	n.adjust(s.Direct-n.own, 0, 0)
	n.own = s.Direct
	a.linkFiles(n, s.Links)
	for name, child := range n.children {
		if replaced || s.Dirs[name] != child.inode {
			a.remove(child)
		}
	}
	if len(s.Dirs) == 0 {
		return
	}
	loc := n.location()
	base := filepath.Join(a.byAlias[loc.Alias], loc.Path)
	for name, ino := range s.Dirs {
		if child := n.children[name]; child != nil {
			n.lane.queue = append(n.lane.queue, child)
			continue
		}
		if a.roots[filepath.Join(base, name)] != nil {
			continue
		}
		if n.children == nil {
			n.children = map[string]*usageDir{}
		}
		n.children[name] = a.add(n, name, ino)
	}
}
