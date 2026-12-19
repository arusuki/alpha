package storage

import "time"

const defaultPoll = time.Hour

// A pass starts at each root and queues children only after their parent
// was enumerated. No directory can be visited twice in the same pass.
type pollCycle struct {
	interval                    time.Duration
	started, finished           time.Time
	lastDuration                time.Duration
	rounds, fragments, previous int64
}

func (c *pollCycle) begin(now time.Time) {
	c.started = now
	c.finished = time.Time{}
	c.fragments = 0
}

func (c *pollCycle) finish(now time.Time) {
	c.finished = now
	c.lastDuration = now.Sub(c.started)
	c.rounds++
	c.previous = c.fragments
}

func (c *pollCycle) nextStart() time.Time {
	return c.started.Add(c.interval)
}

func (a *tallyIndex) restart(now time.Time) {
	if !a.active || a.cycle.finished.IsZero() || now.Before(a.cycle.nextStart()) {
		return
	}
	a.beginPass(now)
}

func (a *tallyIndex) beginPass(now time.Time) {
	a.cycle.begin(now)
	for _, root := range a.roots {
		l := root.lane
		if l.busy != 0 || len(l.queue) > 0 || l.image && root.gaps == 0 {
			continue
		}
		l.queue = append(l.queue, root)
	}
	a.finishPass(now)
}

func (a *tallyIndex) finishPass(now time.Time) {
	if !a.active || !a.cycle.finished.IsZero() {
		return
	}
	for _, l := range a.lanes {
		if !l.browser && (len(l.queue) > 0 || l.busy != 0) {
			return
		}
	}
	a.cycle.finish(now)
}
