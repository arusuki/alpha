package storage

import (
	"slices"
	"sort"
	"time"
)

const (
	visibleDelay = 5 * time.Second
	idleDelay    = time.Minute
)

// The queue contains one entry per cached page except while it is being read.
type pageQueue []*scanJob

func (q *pageQueue) put(j *scanJob, due time.Time) {
	if j.running {
		return
	}
	if i := slices.Index(*q, j); i >= 0 {
		*q = slices.Delete(*q, i, i+1)
	}
	j.due = due
	i := sort.Search(len(*q), func(i int) bool { return (*q)[i].due.After(due) })
	*q = slices.Insert(*q, i, j)
}

func (idx *mountIndex) deadline() (time.Time, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if len(idx.queue) == 0 {
		return time.Time{}, false
	}
	return idx.queue[0].due, true
}

func (idx *mountIndex) take(now time.Time, urgent bool) *scanJob {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for i, j := range idx.queue {
		if j.due.After(now) {
			break
		}
		if urgent && !idx.pending[j.path] && j.readers == 0 && (j.path != "" || !j.checked.IsZero()) {
			continue
		}
		idx.queue = slices.Delete(idx.queue, i, i+1)
		j.running = true
		return j
	}
	return nil
}

func (idx *mountIndex) wake() {
	if idx.tally != nil {
		idx.tally.kick()
	}
}

func (idx *mountIndex) requeue(j *scanJob) {
	delay := idleDelay
	if j.readers > 0 {
		delay = visibleDelay
	}
	idx.queue.put(j, j.checked.Add(delay))
	idx.wake()
}

func (idx *mountIndex) subscribe(path string) *scanJob {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	j := idx.pages[path]
	if j != nil {
		j.readers++
		if j.readers == 1 && !j.checked.IsZero() && !idx.pending[path] {
			idx.requeue(j)
		}
	}
	return j
}

func (idx *mountIndex) unsubscribe(j *scanJob) {
	if j == nil {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	j.readers--
	if j.readers == 0 && idx.pages[j.path] == j && !j.checked.IsZero() && !idx.pending[j.path] {
		idx.requeue(j)
	}
}

func (idx *mountIndex) reload(path string) {
	if idx.pending[path] {
		return
	}
	idx.pending[path] = true
	j := idx.pages[path]
	if j == nil {
		idx.schedule(path, false)
	} else if j.running {
		j.again = true
	} else {
		idx.queue.put(j, time.Time{})
	}
	idx.wake()
}
