package storage

import (
	"bufio"
	"context"
	"encoding/gob"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type indexLink struct {
	session  string
	tally    *tallyIndex
	conn     net.Conn
	commands chan indexRequest
	aliases  map[mountKey]string
	done     chan struct{}
}

type workerIndexes struct {
	mu       sync.Mutex
	sources  map[mountKey]*mountIndex
	tracking bool
	link     *indexLink
	wg       sync.WaitGroup
}

func (pool *workerIndexes) get(session string, key mountKey, start bool) *mountIndex {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	link := pool.link
	if link == nil || link.session != session || link.aliases[key] == "" {
		return nil
	}
	idx := pool.sources[key]
	if idx == nil && start {
		idx = link.browse(key, nil)
		pool.sources[key] = idx
		link.tally.addBrowserRoot(key.source, idx.alias)
	}
	return idx
}

func (pool *workerIndexes) connected(id string) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.link != nil && pool.link.session == id
}

func (pool *workerIndexes) done() <-chan struct{} {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.link == nil {
		return nil
	}
	return pool.link.done
}

func (pool *workerIndexes) attach(s *workspaceSession, conn net.Conn) {
	link := &indexLink{tally: newTally(), session: s.Session, conn: conn, aliases: map[mountKey]string{}, done: make(chan struct{})}
	for _, t := range s.Targets {
		for _, src := range t.Sources {
			key := t.key(src)
			link.aliases[key] = src.Alias
		}
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()

	link.commands = make(chan indexRequest, 16)
	if pool.sources == nil {
		pool.sources = map[mountKey]*mountIndex{}
	}
	for key, prev := range pool.sources {
		alias := link.aliases[key]
		if alias == "" {
			delete(pool.sources, key)
			continue
		}
		pool.sources[key] = link.browse(key, prev.restore)
	}
	if pool.tracking {
		link.tally.start(s.resources)
	}
	for key, idx := range pool.sources {
		link.tally.addBrowserRoot(key.source, idx.alias)
	}
	pool.link = link
	pool.wg.Go(func() { pool.send(link) })
	pool.wg.Go(func() {
		err := pool.receive(link)
		pool.mu.Lock()
		defer pool.mu.Unlock()
		if pool.link != link {
			return
		}
		log.Printf("节点目录复查中断：%v", err)
		pool.disconnect().Close()
	})
}

func (pool *workerIndexes) detach() net.Conn {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.disconnect()
}

func (pool *workerIndexes) disconnect() net.Conn {
	if pool.link == nil {
		return nil
	}
	close(pool.link.done)
	conn := pool.link.conn
	pool.link = nil
	for _, idx := range pool.sources {
		idx.fail("节点挂载正在重新连接")
	}
	return conn
}

func (link *indexLink) browse(key mountKey, restore []string) *mountIndex {
	idx := newMountIndex()
	idx.alias, idx.commands = link.aliases[key], link.commands
	idx.restore = restore
	idx.resume = map[string][]string{}
	for _, path := range restore {
		parent, _ := filepath.Split(path)
		parent = strings.TrimSuffix(parent, "/")
		idx.resume[parent] = append(idx.resume[parent], path)
	}
	link.tally.lanes = append(link.tally.lanes, &idx.lane)
	idx.schedule("", true)
	link.tally.kick()
	return idx
}

func (pool *workerIndexes) send(link *indexLink) {
	var next <-chan time.Time
	var deadline time.Time
	encoder := gob.NewEncoder(link.conn)
	for {
		select {
		case <-link.done:
			return
		case req := <-link.commands:
			pool.mu.Lock()
			req.view.enqueue(req.path)
			pool.mu.Unlock()
		case <-link.tally.wake:
		case <-next:
			next = nil
			pool.mu.Lock()
			paths := link.tally.next(time.Now())
			pool.mu.Unlock()
			if len(paths) > 0 && encoder.Encode(paths) != nil {
				link.conn.Close()
				return
			}
		}
		pool.mu.Lock()
		delay := link.tally.delay(time.Now())
		pool.mu.Unlock()
		due := time.Now().Add(delay)
		if delay >= 0 && (next == nil || due.Before(deadline)) {
			deadline = due
			next = time.After(delay)
		}
	}
}

func (pool *workerIndexes) receive(link *indexLink) error {
	decoder := gob.NewDecoder(bufio.NewReaderSize(link.conn, 256*1024))
	for {
		var samples []tallySample
		if err := decoder.Decode(&samples); err != nil {
			return err
		}
		if err := pool.consume(link, samples); err != nil {
			return err
		}
	}
}

// The parent directory is private. Only the socket itself is bind-mounted,
// read-only, and its pathname disappears immediately after the handshake.
func (node *nodeWorkspace) launch(ctx context.Context, owner string, plan workspacePlan) (*workspaceSession, error) {
	dir, err := os.MkdirTemp("/tmp", "alpha-index-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(dir)
	path := filepath.Join(dir, "worker.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	if err = os.Chmod(path, 0o666); err != nil {
		return nil, err
	}
	args, err := plan.runArgs(owner, path)
	if err != nil {
		return nil, err
	}
	out, err := node.docker(ctx, args...)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(out)
	if !containerPattern.MatchString(id) {
		return nil, fmt.Errorf("Docker 未返回运维容器完整 ID")
	}
	listener.SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := listener.AcceptUnix()
	if err != nil {
		_, _ = node.docker(context.Background(), "rm", "-f", id)
		return nil, fmt.Errorf("运维容器未连接到 worker：%w", err)
	}
	s := &workspaceSession{Session: id, Targets: plan.targets, digest: plan.digest, resources: plan.resources}
	node.indexes.attach(s, conn)
	node.current.Store(s)
	return s, nil
}

// Start launches the shared process without walking any directory. Once
// connected, it sleeps until the socket breaks or the worker shuts down.
func (h *Handler) Start(parent context.Context) {
	node := &h.workspaceNode
	ctx, cancel := context.WithCancel(parent)
	node.cancel = cancel
	node.stopped = make(chan struct{})
	go func() {
		defer close(node.stopped)
		backoff := time.Second
		for ctx.Err() == nil {
			if done := node.indexes.done(); done != nil {
				backoff = time.Second
				select {
				case <-ctx.Done():
					return
				case <-done:
					continue
				}
			}
			_, _, err := h.manageWorkspace(ctx, "worker", workspaceRequest{Action: "start"})
			if err != nil {
				log.Printf("节点只读运维容器暂不可用：%v", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = min(2*backoff, time.Minute)
			}
		}
	}()
}

func (h *Handler) Close() {
	node := &h.workspaceNode
	if node.cancel != nil {
		node.cancel()
		<-node.stopped
	}
	node.lifecycle.Lock()
	defer node.lifecycle.Unlock()
	if s := node.current.Load(); s != nil && node.indexes.connected(s.Session) {
		if err := h.stopWorkspace(context.Background(), "worker", s); err != nil {
			log.Printf("关闭运维容器：%v", err)
		}
	}
	if conn := node.indexes.detach(); conn != nil {
		conn.Close()
	}
	node.indexes.wg.Wait()
}

func (pool *workerIndexes) consume(link *indexLink, samples []tallySample) error {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.link != link {
		return net.ErrClosed
	}
	if !link.tally.complete(samples) {
		return fmt.Errorf("目录用量响应与请求不符")
	}
	for key, idx := range pool.sources {
		idx.rollup(link.tally.roots[key.source])
	}
	return nil
}
