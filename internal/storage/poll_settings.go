package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"project-alpha/internal/fsutil"
	"project-alpha/internal/httpapi"
)

const pollConfig = "capacity-interval-minutes"

type pollStatus struct {
	QueuedSeconds   int64 `json:"queued_seconds,omitempty"`
	Interval        int   `json:"interval_minutes"`
	Started         int64 `json:"started"`
	Finished        int64 `json:"finished,omitempty"`
	LastSeconds     int64 `json:"last_seconds,omitempty"`
	EstimatedFinish int64 `json:"estimated_finish,omitempty"`
}

func (c *pollCycle) status(now time.Time) *pollStatus {
	s := &pollStatus{Interval: int(c.interval / time.Minute), Started: c.started.Unix(), LastSeconds: int64(c.lastDuration.Round(time.Second) / time.Second)}
	if !c.finished.IsZero() {
		s.Finished = c.finished.Unix()
		s.LastSeconds = max(s.LastSeconds, 1)
	}
	if c.previous == 0 {
		return s
	}
	duration := c.lastDuration
	if !c.finished.IsZero() {
		s.EstimatedFinish = max(now.Unix(), s.Finished, c.nextStart().Unix()) + s.LastSeconds
	} else {
		if c.fragments >= scanSlots && c.fragments < c.previous {
			duration = time.Duration(float64(now.Sub(c.started)) * float64(c.previous) / float64(c.fragments))
		}
		if end := c.started.Add(duration); end.After(now) {
			s.EstimatedFinish = end.Unix()
		}
	}
	return s
}

func pollMinutes(n int) bool { return n >= 5 && n <= 240 && n%5 == 0 }

func readPollInterval(dir string) (time.Duration, error) {
	raw, err := os.ReadFile(filepath.Join(dir, pollConfig))
	if os.IsNotExist(err) {
		return defaultPoll, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || !pollMinutes(n) {
		return 0, fmt.Errorf("%s 中的同步周期无效，需为 5 到 240 分钟的 5 分钟倍数", pollConfig)
	}
	return time.Duration(n) * time.Minute, nil
}

func (h *Handler) configurePoll(ctx context.Context, actor string, q workspaceRequest) (int, any, error) {
	if !pollMinutes(q.Interval) || q != (workspaceRequest{Action: "poll", Session: q.Session, Interval: q.Interval}) {
		return 0, nil, httpapi.NewError(400, "同步周期应为 5 到 240 分钟，步长为 5 分钟")
	}
	node := &h.workspaceNode
	ctx, err := node.acquireLifecycle(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer node.releaseLifecycle()
	pool := &node.indexes
	if !pool.connected(q.Session) {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	value := strconv.Itoa(q.Interval)
	if err := fsutil.WritePrivate(filepath.Join(h.db.Directory, pollConfig), []byte(value+"\n")); err != nil {
		return 0, nil, err
	}
	return h.applySavedPoll(actor, q)
}

func (h *Handler) applySavedPoll(actor string, q workspaceRequest) (int, any, error) {
	status := h.workspaceNode.indexes.applyPoll(q)
	detail := fmt.Sprintf("interval_minutes=%d", q.Interval)
	if status == nil {
		if err := h.db.Audit(actor, "storage.poll.pending", detail); err != nil {
			return 0, nil, fmt.Errorf("同步周期已保存，应用和审计失败：%w", err)
		}
		return 0, nil, httpapi.NewError(409, "同步周期已保存，应用失败，请重新连接节点确认")
	}
	if err := h.db.Audit(actor, "storage.poll.applied", detail); err != nil {
		return 0, nil, fmt.Errorf("同步周期已保存并应用，审计失败：%w", err)
	}
	return 200, status, nil
}

func (pool *workerIndexes) applyPoll(q workspaceRequest) *pollStatus {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.interval = time.Duration(q.Interval) * time.Minute
	if pool.link == nil || pool.link.session != q.Session {
		return nil
	}
	a := pool.link.tally
	a.cycle.interval = pool.interval
	a.kick()
	return a.pollStatus(time.Now())
}

func (h *Handler) recheck(q workspaceRequest) (int, any, error) {
	if q != (workspaceRequest{Action: "recheck", Session: q.Session}) {
		return 0, nil, httpapi.NewError(400, "整盘复查参数无效")
	}
	pool := &h.workspaceNode.indexes
	pool.mu.Lock()
	defer pool.mu.Unlock()
	link := pool.link
	if link == nil || link.session != q.Session || !link.tally.active {
		return 0, nil, httpapi.NewError(409, "请重新打开节点存储页")
	}
	a := link.tally
	if !a.cycle.finished.IsZero() {
		a.beginPass(time.Now())
		a.kick()
	}
	return 200, a.pollStatus(time.Now()), nil
}

func (a *tallyIndex) pollStatus(now time.Time) *pollStatus {
	s := a.cycle.status(now)
	if s.Finished == 0 && a.cycle.fragments > 0 {
		queued := 0
		for _, lane := range a.lanes {
			if !lane.browser {
				queued += len(lane.queue) + lane.busy
			}
		}
		s.QueuedSeconds = int64(now.Sub(a.cycle.started).Seconds() * float64(queued) / float64(a.cycle.fragments))
	}
	return s
}
