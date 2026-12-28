package storage

import (
	"path/filepath"
	"strings"
	"time"

	"project-alpha/internal/platform"
)

const expandLimit = 64

// A page has at most one job. Expansions, recovery and automatic checks
// all spend slots from the same budget as the physical accounting pass.
func (idx *mountIndex) schedule(path string, expand bool) {
	if j := idx.pages[path]; j != nil {
		j.expand = j.expand || expand
		return
	}
	j := &scanJob{view: idx, path: path, expand: expand}
	idx.pages[path] = j
	idx.queue.put(j, time.Time{})
	idx.wake()
}

func (idx *mountIndex) enqueue(path string) {
	n := idx.tree.find(path)
	if n != nil && n.expanded {
		idx.children(path, n)
		delete(idx.pending, path)
		idx.signal()
		return
	}
	idx.pending[path] = true
	base := ""
	for part := range strings.SplitSeq(path, "/") {
		base = filepath.Join(base, part)
		if n := idx.tree.find(base); n != nil && n.expanded {
			continue
		}
		idx.schedule(base, base == path)
		if j := idx.pages[base]; !j.running {
			idx.queue.put(j, time.Time{})
		}
		idx.wake()
	}
}

func (idx *mountIndex) children(path string, n *diskEntry) {
	count := 0
	for name, c := range n.children {
		if !c.expandable(path) {
			continue
		}
		child := filepath.Join(path, name)
		if idx.pages[child] != nil {
			continue
		}
		idx.schedule(child, false)
		count++
		if count == expandLimit {
			return
		}
	}
}

func (idx *mountIndex) refresh(j *scanJob, sample tallySample) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	path := j.path
	j.running = false
	if j.again {
		j.again = false
		idx.queue.put(j, time.Time{})
		return
	}
	delete(idx.pending, path)
	n := idx.tree.find(path)
	if n == nil {
		delete(idx.pages, path)
		idx.signal()
		return
	}
	idx.tree.at = platform.Now()
	idx.tree.revision++
	if sample.Issue == scanGone && n.parent != nil {
		idx.tree.remove(n)
		idx.dirty = true
		delete(idx.pages, path)
		idx.signal()
		return
	}
	j.checked = time.Now()
	idx.requeue(j)
	if sample.Issue != scanOK {
		if path == "" {
			idx.failure = "挂载不可读取，等待复查"
			idx.ready = false
		}
		if !n.failed {
			n.failed = true
			idx.tree.adjust(n, 0, 1)
		}
		idx.signal()
		return
	}
	idx.tree.replace(n, sample.Entries)
	idx.dirty = idx.dirty || n.revision == idx.tree.revision
	if path == "" {
		idx.ready = true
		idx.failure = ""
		idx.restore = nil
	}
	// A child must not finish before its wide parent has published.
	for _, child := range idx.resume[path] {
		if idx.tree.find(child) != nil {
			idx.schedule(child, false)
		}
	}
	delete(idx.resume, path)
	if j.expand {
		idx.children(path, n)
		j.expand = false
	}
	idx.signal()
}
