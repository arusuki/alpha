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
	mu           sync.Mutex
	tree         *diskTree
	generation   string
	ready        bool
	dirty        bool
	laneRevision uint64
	pages        map[string]*scanJob
	failure      string
	changed      chan struct{}
	alias        string
	queue        pageQueue
	tally        *tallyIndex
	pending      map[string]bool
	restore      []string
	resume       map[string][]string
}

func newMountIndex() *mountIndex {
	return &mountIndex{tree: newDiskTree(), pages: map[string]*scanJob{}, pending: map[string]bool{}, generation: platform.RandomHex(12), changed: make(chan struct{})}
}

func (idx *mountIndex) signal() {
	close(idx.changed)
	idx.changed = make(chan struct{})
}

func (idx *mountIndex) endSession() {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.generation = platform.RandomHex(12)
	idx.signal()
}

func (idx *mountIndex) fail(message string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.ready {
		idx.restore = idx.tree.root.expandedPaths("", nil)
		for _, waiting := range idx.resume {
			idx.restore = append(idx.restore, waiting...)
		}
	}
	idx.ready = false
	idx.tree = nil
	idx.tally = nil
	idx.queue = nil
	clear(idx.pages)

	clear(idx.pending)
	idx.failure = message
	idx.signal()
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
	job := idx.subscribe(path)
	defer idx.unsubscribe(job)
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

func (idx *mountIndex) page(ctx context.Context, q workspaceRequest) (object, string, string) {
	idx.firstPage(ctx)
	page, version, failure := idx.view(q)
	if q.Refresh && page != nil && page["measuring"] == true {
		// A large page can outlast this request. Its building revision lets the
		// normal subscription pick up completion without a second refresh.
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if idx.wait(wait, q.Path, version) {
			q.Refresh = false
			return idx.view(q)
		}
	}
	return page, version, failure
}

func (idx *mountIndex) view(q workspaceRequest) (object, string, string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !idx.ready {
		return nil, idx.version(q.Path), idx.failure
	}
	n := idx.tree.find(q.Path)
	if n == nil {
		if q.Expand {
			idx.enqueue(q.Path)
			return nil, idx.version(q.Path), ""
		}
		return nil, idx.version(q.Path), "此目录不在当前索引中"
	}
	if q.Refresh {
		idx.reload(q.Path)
	} else if !n.expanded && !n.failed || q.Expand && n.hasFrontier(q.Path) {
		idx.enqueue(q.Path)
	}
	version := idx.version(q.Path)
	if n.failed {
		return nil, version, "目录不可读取"
	}
	if !n.expanded {
		return nil, version, ""
	}
	result := n.page(q.Path, q.Offset)
	result["revision"] = version
	result["can_expand"] = n.hasFrontier(q.Path)
	result["measuring"] = idx.pending[q.Path]
	return result, version, ""
}

func (n *diskEntry) hasFrontier(path string) bool {
	for _, child := range n.children {
		if child.expandable(path) {
			return true
		}
	}
	return false
}

// Replace only the placeholder at the boundary of the visible tree. A
// directory with file rows already has its own inode accounting.
func (idx *mountIndex) rollup(root *usageDir) {
	if root == nil {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !idx.ready {
		return
	}
	if !idx.dirty && idx.laneRevision == root.lane.revision {
		return
	}
	idx.dirty = false
	idx.laneRevision = root.lane.revision
	idx.tree.revision++
	if idx.tree.rollup(idx.tree.root, root, idx.tree.linkOffsets(root)) {
		idx.signal()
	}
}

// Collapsed subtrees carry physical credits. A browser counts each
// linked inode once in its own mount, preferring a visible file row.
func (t *diskTree) linkOffsets(root *usageDir) map[*usageDir]int64 {
	offsets := map[*usageDir]int64{}
	for id, f := range root.lane.files {
		var local *usageDir
		if f.first.root() == root {
			local = f.first
		} else {
			for n := range f.names {
				if n.root() == root && (local == nil || n.location().Path < local.location().Path) {
					local = n
				}
			}
		}
		if local == nil {
			continue
		}
		delta := f.bytes
		if t.files[id] != nil {
			delta = 0
		}
		if local == f.first {
			delta -= f.bytes
		}
		if delta == 0 {
			continue
		}
		for n := local; n != nil; n = n.parent {
			offsets[n] += delta
		}
	}
	return offsets
}

func (t *diskTree) rollup(n *diskEntry, u *usageDir, offsets map[*usageDir]int64) bool {
	if !n.expanded {
		if !u.ready || n.failed {
			return false
		}
		pending := 0
		if u.pending != 0 {
			pending = 1
		}
		bytes := u.bytes + offsets[u]
		if n.own == bytes && n.pending == pending && n.gaps == u.gaps {
			return false
		}
		t.at = platform.Now()
		n.markPending(pending - n.pending)
		n.markGaps(u.gaps - n.gaps)
		t.adjust(n, bytes-n.own, 0)
		n.own = bytes
		return true
	}
	changed := false
	for name, dir := range u.children {
		child := n.children[name]
		if child != nil && child.kind == "directory" && child.inode == dir.inode && t.rollup(child, dir, offsets) {
			changed = true
		}
	}
	return changed
}
