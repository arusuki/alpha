package storage

import (
	"maps"
	"path/filepath"
	"time"
)

const (
	scanSlots  = 8
	scanPause  = 30 * time.Millisecond
	lightPause = 15 * time.Millisecond
	// Keep resumable cursors separate from the per-batch budget. Two are
	// exclusive to user requests, so even a full background cannot block them.
	cursorCount      = 2 * scanSlots
	interactiveSlots = 2
)

type scanJob struct {
	expand         bool
	dir            *usageDir
	view           *mountIndex
	path           string
	checked        time.Time
	due            time.Time
	readers        int
	running, again bool
	sample         tallySample
}

type scanLane struct {
	object                *fileKey
	issues                [len(scanReasons)]int
	vanished              int
	busy                  int
	files                 map[fileKey]*usageLink
	dirty, image, browser bool
	revision              uint64
	queue                 []*usageDir
}

func (l *scanLane) mark() {
	l.dirty = true
	l.revision++
}

func (a *tallyIndex) pickDir() *scanJob {
	for range a.lanes {
		l := a.lanes[a.turn]
		a.turn = (a.turn + 1) % len(a.lanes)
		if len(l.queue) == 0 {
			continue
		}
		d := l.queue[0]
		l.queue[0] = nil
		l.queue = l.queue[1:]
		l.busy++
		return &scanJob{dir: d}
	}
	return nil
}

func (a *tallyIndex) pickPage(now time.Time, urgent bool) *scanJob {
	for range a.views {
		idx := a.views[a.viewTurn]
		a.viewTurn = (a.viewTurn + 1) % len(a.views)
		if j := idx.take(now, urgent); j != nil {
			return j
		}
	}
	return nil
}

func (a *tallyIndex) path(slot int, j *scanJob) tallyPath {
	var p tallyPath
	if j.view != nil {
		p = tallyPath{Alias: j.view.alias, Path: j.path, Details: true}
	} else {
		p = j.dir.location()
		if p.Path == "" {
			p.Expected = j.dir.lane.object
		}
		p.Skip = a.exclude[filepath.Join(a.byAlias[p.Alias], p.Path)]
	}
	p.Resume, p.Slot = j.sample.More, slot
	a.slots[slot] = j
	a.flight = append(a.flight, slot)
	return p
}

// Directory cursors live in the helper. Keep each job in its slot, but
// restart its unpublished listing from the beginning on the new connection.
func (a *tallyIndex) interrupt() {
	a.flight = nil
	for _, j := range a.slots {
		if j != nil {
			j.sample = tallySample{}
		}
	}
	for _, idx := range a.views {
		idx.endSession()
	}
}

func (a *tallyIndex) next(now time.Time) []tallyPath {
	if len(a.flight) > 0 {
		return nil
	}
	if a.active && a.cycle.due(now) {
		a.beginPass(now)
	}
	a.sent = now
	var paths []tallyPath
	const normal = cursorCount - interactiveSlots
	for slot := normal; slot < cursorCount; slot++ {
		j := a.slots[slot]
		if j == nil {
			j = a.pickPage(now, true)
		}
		if j != nil {
			paths = append(paths, a.path(slot, j))
		}
	}
	// Rotate the start slot, leaving wide scans open across turns.
	for range normal {
		if len(paths) == scanSlots {
			break
		}
		slot := a.cursor
		a.cursor = (a.cursor + 1) % normal
		j := a.slots[slot]
		if j == nil && len(paths)%2 == 0 {
			j = a.pickPage(now, false)
		}
		if j == nil {
			j = a.pickDir()
		}
		if j == nil {
			j = a.pickPage(now, false)
		}
		if j != nil {
			paths = append(paths, a.path(slot, j))
		}
	}
	if len(paths) == 0 {
		a.finishPass(now)
	}
	return paths
}

func (a *tallyIndex) delay(now time.Time) time.Duration {
	if len(a.flight) > 0 {
		return -1
	}
	for _, j := range a.slots {
		if j != nil {
			return a.pause
		}
	}
	for _, l := range a.lanes {
		if len(l.queue) > 0 {
			return a.pause
		}
	}
	var due time.Time
	if !a.cycle.finished.IsZero() {
		due = a.cycle.nextStart()
	}
	for _, v := range a.views {
		if d, ok := v.deadline(); ok && (due.IsZero() || d.Before(due)) {
			if !d.After(now) {
				return scanPause
			}
			due = d
		}
	}
	if due.IsZero() {
		return -1
	}
	return max(scanPause, due.Sub(now))
}

func (j *scanJob) merge(s tallySample) {
	if !j.sample.More {
		j.sample = s
		return
	}
	prev := &j.sample
	prev.Direct += s.Direct
	if prev.Issue == scanOK || s.Issue == scanGone {
		prev.Issue = s.Issue
	}
	prev.More = s.More
	prev.Entries = append(prev.Entries, s.Entries...)
	if prev.Dirs == nil {
		prev.Dirs = s.Dirs
	} else {
		maps.Copy(prev.Dirs, s.Dirs)
	}
	if prev.Links == nil {
		prev.Links = s.Links
	} else {
		maps.Copy(prev.Links, s.Links)
	}
}

// Spend less time idle only for quick batches with at most one fragment
// of names in total. Wide directories, failures and slow disks keep the full pause.
func batchPause(elapsed time.Duration, samples []tallySample) time.Duration {
	if elapsed > lightPause/2 {
		return scanPause
	}
	seen := 0
	for _, s := range samples {
		seen += s.Seen
		if s.More || s.Issue != scanOK || seen > scanNames || len(s.Entries) != 0 {
			return scanPause
		}
	}
	return lightPause
}

func (a *tallyIndex) complete(samples []tallySample) bool {
	if len(a.flight) == 0 || len(samples) != len(a.flight) {
		return false
	}
	for _, sample := range samples {
		if sample.Issue > scanRead {
			return false
		}
	}
	changed := false
	for i, slot := range a.flight {
		j := a.slots[slot]
		if j.dir != nil && !j.dir.lane.browser {
			a.cycle.fragments++
		}
		j.merge(samples[i])
		if j.sample.More {
			continue
		}
		a.slots[slot] = nil
		if j.view != nil {
			j.view.refresh(j)
		} else {
			lane := j.dir.lane
			lane.busy--
			before := lane.revision
			a.update(j.dir, j.sample)
			if !lane.browser && lane.revision != before {
				changed = true
			}
		}
		j.sample = tallySample{}
	}
	a.pause = batchPause(time.Since(a.sent), samples)
	a.flight = nil
	if changed {
		a.signal()
	}
	a.finishPass(time.Now())
	a.kick()
	return true
}
