package cluster

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"project-alpha/internal/httpapi"
	link "project-alpha/internal/interconnect"
)

type linkController struct {
	*nodeFleet
	mutations sync.Map // Endpoint attach, release and ownership changes.
	mu        sync.Mutex
	requests  sync.WaitGroup
	inflight  map[string]*linkFlight
	retries   map[string]bool
	scanAll   bool
	wake      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
}

type linkFlight struct {
	revision int64
	again    bool
}

type deliveryRequest struct {
	only       string
	force      bool
	background bool
}

func newLinkController(fleet *nodeFleet) *linkController {
	ctx, cancel := context.WithCancel(context.Background())
	h := &linkController{
		nodeFleet: fleet,
		inflight:  make(map[string]*linkFlight),
		retries:   make(map[string]bool),
		scanAll:   true,
		wake:      make(chan struct{}, 1),
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	go h.retryLoop()
	return h
}

func (h *linkController) beginRequest() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() != nil {
		return httpapi.NewError(503, "总控正在关闭")
	}
	h.requests.Add(1)
	return nil
}

func (h *linkController) close() {
	h.mu.Lock()
	h.cancel()
	h.mu.Unlock()
	<-h.done
	h.requests.Wait()
}

func (h *linkController) signal() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Reserve nodes and snapshot the local intent together. A later revision
// targeting a busy worker is delivered after its current attempt completes.
func (h *linkController) reserve(req deliveryRequest) (linkView, []linkDelivery, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.ctx.Err(); err != nil {
		return linkView{}, nil, err
	}
	if req.background && !h.scanAll && len(h.retries) == 0 {
		return linkView{}, nil, nil
	}
	v, err := h.linkView()
	if err != nil {
		h.scanAll = true
		h.signal()
		return linkView{}, nil, err
	}
	retries, scanAll := h.retries, h.scanAll
	if req.background {
		h.retries = make(map[string]bool)
		h.scanAll = false
	}
	var batch []linkDelivery
	for _, n := range v.Nodes {
		if n.Desired == 0 || req.only != "" && req.only != n.ID {
			continue
		}
		if req.background && !scanAll && !retries[n.ID] {
			continue
		}
		if !req.force && !retries[n.ID] && n.Desired == n.Applied && n.Error == "" {
			continue
		}
		if active := h.inflight[n.ID]; active != nil {
			if active.revision != n.Desired {
				active.again = true
			}
			continue
		}
		delete(h.retries, n.ID)
		h.inflight[n.ID] = &linkFlight{revision: n.Desired}
		batch = append(batch, n)
	}
	return v, batch, nil
}

type linkResult struct {
	node     string
	revision int64
	err      error
}

// Each acknowledgement applies only to the exact desired revision. Keep
// tombstones and allocations until both peers have confirmed withdrawal.
func saveLinkResults(tx *sql.Tx, results []linkResult) error {
	for _, a := range results {
		var err error
		if a.err != nil {
			_, err = tx.Exec("UPDATE link_nodes SET error=? WHERE node=? AND desired=?", a.err.Error(), a.node, a.revision)
		} else {
			_, err = tx.Exec("UPDATE link_nodes SET applied=?,error='' WHERE node=? AND desired=?", a.revision, a.node, a.revision)
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM link_connections WHERE removing=1 AND revision <= (SELECT applied FROM link_nodes WHERE node=json_extract(config,'$.a.node')) AND revision <= (SELECT applied FROM link_nodes WHERE node=json_extract(config,'$.b.node'))`); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM link_endpoints WHERE removing=1 AND node IN (SELECT node FROM link_nodes WHERE applied=desired AND error='')")
	return err
}

func (h *linkController) complete(results []linkResult, persistErr error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range results {
		active := h.inflight[a.node]
		delete(h.inflight, a.node)
		var api *httpapi.Error
		if persistErr != nil || active.again || errors.As(a.err, &api) && api.Status >= 500 {
			h.retries[a.node] = true
		}
	}
	if len(h.retries) > 0 {
		h.signal()
	}
}

func (h *linkController) deliverLinks(ctx context.Context, req deliveryRequest) error {
	v, batch, err := h.reserve(req)
	if err != nil || len(batch) == 0 && !v.hasTombstones() {
		return err
	}
	var wg sync.WaitGroup
	results := make([]linkResult, len(batch))
	for i, n := range batch {
		results[i] = linkResult{node: n.ID, revision: n.Desired}
		if !v.retired(n) {
			wg.Go(func() { results[i].err = h.deliverLink(ctx, n, v.config(n)) })
		}
	}
	wg.Wait()
	err = h.DB.Transaction(func(tx *sql.Tx) error {
		return saveLinkResults(tx, results)
	})
	h.complete(results, err)
	return err
}

func (h *linkController) replayWorker(ctx context.Context, only string) error {
	if err := h.beginRequest(); err != nil {
		return err
	}
	defer h.requests.Done()
	ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	stop := context.AfterFunc(h.ctx, cancel)
	defer stop()
	return h.deliverLinks(ctx, deliveryRequest{only: only, force: true})
}

// Retry transient failures with capped backoff. There is no polling while
// all requested revisions are settled.
func (h *linkController) retryLoop() {
	defer close(h.done)
	delay := time.Second
	for h.ctx.Err() == nil {
		if err := h.deliverLinks(h.ctx, deliveryRequest{background: true}); err != nil && h.ctx.Err() == nil {
			log.Printf("互联恢复: %v", err)
		}
		h.mu.Lock()
		pending := h.scanAll || len(h.retries) > 0
		select {
		case <-h.wake:
		default:
		}
		h.mu.Unlock()
		if !pending {
			delay = time.Second
			select {
			case <-h.ctx.Done():
				return
			case <-h.wake:
			}
		}
		select {
		case <-h.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 30*time.Second)
	}
}

func (h *linkController) deliverLink(ctx context.Context, n linkDelivery, c link.Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	var saved struct {
		Desired  int64  `json:"desired"`
		Applied  int64  `json:"applied"`
		Error    string `json:"error"`
		Applying int64  `json:"applying"`
		Digest   string `json:"config_digest"`
	}
	if err := h.call(ctx, n.Node, "GET", link.WorkerPath, nil, h.linkActor(), &saved); err != nil {
		return err
	}
	if saved.Applying == c.Revision {
		// An apply outlives a lost HTTP response. Poll its result instead of
		// queueing another slow apply; a process restart clears this marker.
		return httpapi.NewError(503, "worker 正在应用该配置版本，等待执行结果确认")
	}
	force := n.Desired == n.Applied && len(c.Local()) > 0
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(httpapi.JSONText(c))))
	if saved.Desired == c.Revision && saved.Applied == c.Revision && saved.Error == "" && saved.Digest == digest {
		if !force {
			return nil
		}
		// A force replay may fail before updating the worker's intent. Check
		// the runtime before trusting an ACK retained from an earlier success.
		var status link.Status
		err := h.call(ctx, n.Node, "POST", link.WorkerPath, link.Request{Operation: "check", Config: c}, h.linkActor(), &status)
		if err == nil && status.Protocol == link.Protocol && status.Applied == c.Revision && status.Error == "" {
			return nil
		}
		var apiErr *httpapi.Error
		if errors.As(err, &apiErr) && apiErr.Status >= 500 {
			return err
		}
	}
	var status link.Status
	if err := h.call(ctx, n.Node, "POST", link.WorkerPath, link.Request{Operation: "apply", Config: c, Force: force}, h.linkActor(), &status); err != nil {
		return err
	}
	if status.Applied != c.Revision || status.Protocol != link.Protocol || status.Error != "" {
		return fmt.Errorf("worker 未确认配置版本")
	}
	return nil
}
