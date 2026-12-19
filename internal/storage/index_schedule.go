package storage

import (
	"maps"
	"path/filepath"
	"time"
)

const (
	scanSlots    = 8
	scanPause    = 30 * time.Millisecond
	recheckDelay = 30 * time.Second
)

type scanJob struct {
	expand bool
	dir    *usageDir
	view   *mountIndex
	path   string
	due    time.Time
	sample tallySample
}

// New directories and periodic rechecks share a root's turns. Neither
// stream can consume all the slots while the other has work.
type scanLane struct {
	files         map[fileKey]*usageLink
	dirty         bool
	fresh, repeat []*scanJob
	preferRepeat  bool
}

func (l *scanLane) take(now time.Time) *scanJob {
	q := &l.fresh
	if len(l.repeat) > 0 && !l.repeat[0].due.After(now) && (l.preferRepeat || len(*q) == 0) {
		q = &l.repeat
	}
	if len(*q) == 0 {
		return nil
	}
	l.preferRepeat = q == &l.fresh
	j := (*q)[0]
	(*q)[0] = nil
	*q = (*q)[1:]
	return j
}

func (a *tallyIndex) pick(now time.Time) *scanJob {
	for range a.lanes {
		lane := a.lanes[a.turn]
		a.turn = (a.turn + 1) % len(a.lanes)
		if j := lane.take(now); j != nil {
			return j
		}
	}
	return nil
}

func (a *tallyIndex) next(now time.Time) []tallyPath {
	if len(a.flight) > 0 {
		return nil
	}
	var paths []tallyPath
	for slot, j := range a.slots {
		resume := j != nil
		if !resume {
			j = a.pick(now)
		}
		if j == nil {
			continue
		}
		if j.dir != nil && j.dir.dead && !resume {
			continue
		}
		var p tallyPath
		if j.view != nil {
			p = tallyPath{Alias: j.view.alias, Path: j.path, Details: true}
		} else {
			p = j.dir.location()
			p.Skip = a.exclude[filepath.Join(a.byAlias[p.Alias], p.Path)]
		}
		p.Resume, p.Slot = resume, slot
		a.slots[slot] = j
		a.flight = append(a.flight, slot)
		paths = append(paths, p)
	}
	return paths
}

func (a *tallyIndex) delay(now time.Time) time.Duration {
	if len(a.flight) > 0 {
		return -1
	}
	for _, j := range a.slots {
		if j != nil {
			return scanPause
		}
	}
	wait := time.Duration(-1)
	for _, l := range a.lanes {
		if len(l.fresh) > 0 {
			return scanPause
		}
		if len(l.repeat) == 0 {
			continue
		}
		d := max(scanPause, l.repeat[0].due.Sub(now))
		if wait < 0 || wait > d {
			wait = d
		}
	}
	return wait
}

func (j *scanJob) merge(s tallySample) {
	if !j.sample.More {
		j.sample = s
		return
	}
	prev := &j.sample
	prev.Direct += s.Direct
	prev.Failed = prev.Failed || s.Failed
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

func (a *tallyIndex) complete(samples []tallySample) bool {
	if len(a.flight) == 0 || len(a.flight) != len(samples) {
		return false
	}
	changed := false
	for i, slot := range a.flight {
		j := a.slots[slot]
		j.merge(samples[i])
		if j.sample.More {
			continue
		}
		a.slots[slot] = nil
		j.due = time.Now().Add(recheckDelay)
		if j.view != nil {
			j.view.refresh(j)
		} else if !j.dir.dead {
			a.update(j.dir, j.sample)
			l := j.dir.lane
			l.repeat = append(l.repeat, j)
			changed = true
		}
		j.sample = tallySample{}
	}
	a.flight = nil
	if changed {
		a.signal()
	}
	a.kick()
	return true
}
