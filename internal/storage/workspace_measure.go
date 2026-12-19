package storage

import (
	"context"
	"fmt"
	"sync"
	"time"

	"project-alpha/internal/platform"
)

// Members, administrators and browser tabs share one tree per backing mount.
type mountKey struct{ source, instance string }

func (t workspaceTarget) key(src workspaceSource) mountKey {
	key := mountKey{source: src.source}
	if src.Destination == "/" {
		key.instance = t.ID + "/" + t.started
	}
	return key
}

type mountIndex struct {
	mu         sync.Mutex
	tree       *diskTree
	generation string
	ready      bool
	missed     int
	failure    string
	changed    chan struct{}
	alias      string
	commands   chan<- indexRequest
	pending    map[string]bool
	available  uint64
	building   []diskBatch
	restore    []string
}

func newMountIndex() *mountIndex {
	return &mountIndex{tree: newDiskTree(), pending: map[string]bool{}, generation: platform.RandomHex(12), changed: make(chan struct{})}
}

func (idx *mountIndex) signal() {
	close(idx.changed)
	idx.changed = make(chan struct{})
}

func (idx *mountIndex) fail(message string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.ready {
		idx.restore = idx.tree.root.expandedPaths("", nil)
	}
	idx.ready = false
	idx.tree = nil
	idx.building = nil
	clear(idx.pending)
	idx.failure = message
	idx.signal()
}

func (idx *mountIndex) publish(batch diskBatch) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !batch.Commit {
		if !idx.ready {
			idx.tree.apply(batch)
			return false
		}
		idx.building = append(idx.building, batch)
		return false
	}
	idx.tree.at = platform.Now()
	if !idx.ready {
		idx.tree.root.setObserved(idx.tree.at)
	}
	refresh := !idx.ready
	for _, change := range idx.building {
		if idx.tree.apply(change) {
			refresh = true
		}
	}
	idx.building = nil
	idx.ready = true
	idx.restore = nil
	idx.missed = batch.Missed
	idx.available = batch.Available
	idx.tree.revision++
	if batch.Response != "" {
		path := batch.Response[1:]
		delete(idx.pending, path)
	}
	idx.signal()
	return refresh
}

func (idx *mountIndex) request(path string) bool {
	if idx.pending[path] {
		return true
	}
	select {
	case idx.commands <- indexRequest{Alias: idx.alias, Path: path}:
		idx.pending[path] = true
		return true
	default:
		return false
	}
}

func (idx *mountIndex) version(path string) string {
	if idx.failure != "" {
		return idx.generation + "/error"
	}
	if !idx.ready || idx.pending[path] {
		return idx.generation + "/building"
	}
	n := idx.tree.find(path)
	if n == nil {
		return idx.generation + "/missing"
	}
	return fmt.Sprintf("%s/%d", idx.generation, n.revision)
}

func (idx *mountIndex) wait(ctx context.Context, path, after string) bool {
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		idx.mu.Lock()
		changed := idx.changed
		newer := idx.version(path) != after
		idx.mu.Unlock()
		if newer {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-changed:
		}
	}
}

// For small trees the first commit is faster than launching a directory
// listing. A large directory must not hold up the first page.
func (idx *mountIndex) firstPage(ctx context.Context) {
	idx.mu.Lock()
	ready, changed := idx.ready || idx.failure != "", idx.changed
	idx.mu.Unlock()
	if ready {
		return
	}
	select {
	case <-ctx.Done():
	case <-changed:
	case <-time.After(35 * time.Millisecond):
	}
}

func (idx *mountIndex) view(q workspaceRequest) (object, string, string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !idx.ready {
		return nil, idx.version(q.Path), idx.failure
	}
	n := idx.tree.find(q.Path)
	if n == nil {
		if q.Expand && idx.request(q.Path) {
			return nil, idx.version(q.Path), ""
		}
		return nil, idx.version(q.Path), "此目录不在当前索引中"
	}
	if !n.expanded && !n.failed || q.Expand && n.hasFrontier() {
		if !idx.request(q.Path) {
			return nil, idx.version(q.Path), "正在处理其他目录，请稍后再试"
		}
	}
	version := idx.version(q.Path)
	if n.failed {
		return nil, version, "目录不可读取"
	}
	if !n.expanded {
		return nil, version, ""
	}
	result := n.page(q.Offset)
	result["revision"] = version
	result["unwatched"] = idx.missed
	result["can_expand"] = n.hasFrontier()
	result["available"] = idx.available
	result["measuring"] = idx.pending[q.Path]
	return result, version, ""
}

func (n *diskEntry) hasFrontier() bool {
	for _, child := range n.children {
		if child.kind == "directory" && !child.expanded && !child.failed {
			return true
		}
	}
	return false
}

// A background change affects only the first unexpanded ancestor on its path.
func (t *diskTree) boundary(u *usageDir) (*diskEntry, *usageDir) {
	if u.parent == nil {
		return t.root, u
	}
	n, parent := t.boundary(u.parent)
	if n == nil || !n.expanded {
		return n, parent
	}
	child := n.children[u.name]
	if child == nil || child.kind != "directory" || child.inode != u.inode {
		return nil, nil
	}
	return child, u
}

func (idx *mountIndex) refreshBranch(u *usageDir) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !idx.ready {
		return
	}
	n, dir := idx.tree.boundary(u)
	if n != nil && !n.expanded && idx.tree.rollup(n, dir) {
		idx.tree.revision++
		idx.signal()
	}
}

// After a browser expansion several new placeholders may need subtotals.
func (idx *mountIndex) rollup(root *usageDir) {
	if root == nil {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !idx.ready {
		return
	}
	if idx.tree.rollup(idx.tree.root, root) {
		idx.tree.revision++
		idx.signal()
	}
}

func (t *diskTree) rollup(n *diskEntry, u *usageDir) bool {
	if !n.expanded {
		if !u.ready || n.failed {
			return false
		}
		pending := 0
		if u.pending != 0 {
			pending = 1
		}
		if n.own == u.bytes && n.pending == pending && n.gaps == u.gaps {
			return false
		}
		t.at = platform.Now()
		n.markPending(pending - n.pending)
		n.markGaps(u.gaps - n.gaps)
		t.adjust(n, u.bytes-n.own, 0)
		n.own = u.bytes
		return true
	}
	changed := false
	for name, dir := range u.children {
		child := n.children[name]
		if child != nil && child.kind == "directory" && child.inode == dir.inode && t.rollup(child, dir) {
			changed = true
		}
	}
	return changed
}
