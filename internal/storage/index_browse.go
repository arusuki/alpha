package storage

import (
	"path/filepath"
	"strings"

	"project-alpha/internal/platform"
)

type indexRequest struct {
	view *mountIndex
	path string
}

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
	idx.lane.fresh = append(idx.lane.fresh, j)
}

func (idx *mountIndex) enqueue(path string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if !idx.ready {
		return
	}
	n := idx.tree.find(path)
	if n != nil && n.expanded {
		idx.children(path, n)
		delete(idx.pending, path)
		idx.signal()
		return
	}
	base := ""
	for part := range strings.SplitSeq(path, "/") {
		base = filepath.Join(base, part)
		idx.schedule(base, base == path)
	}
}

func (idx *mountIndex) children(path string, n *diskEntry) {
	count := 0
	for name, c := range n.children {
		if c.kind != "directory" || c.expanded || c.failed {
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

func (idx *mountIndex) refresh(j *scanJob) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	path := j.path
	delete(idx.pending, path)
	n := idx.tree.find(path)
	if n == nil {
		delete(idx.pages, path)
		idx.signal()
		return
	}
	idx.lane.repeat = append(idx.lane.repeat, j)
	idx.tree.at = platform.Now()
	idx.tree.revision++
	if j.sample.Failed {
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
	idx.tree.replace(n, j.sample.Entries)
	idx.lane.dirty = true
	idx.available = j.sample.Available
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
