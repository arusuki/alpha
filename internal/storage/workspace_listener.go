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
	session string
	tally   *tallyIndex
	conn    net.Conn

	aliases map[mountKey]string
	done    chan struct{}
}

type workerIndexes struct {
	interval time.Duration
	mu       sync.Mutex
	sources  map[mountKey]*mountIndex
	tracking bool
	digest   string
	tally    *tallyIndex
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
	// The lifecycle lock serializes connections. Retire both old loops before
	// sharing the wake channel with a new sender.
	pool.wg.Wait()
	link := &indexLink{session: s.Session, conn: conn, aliases: map[mountKey]string{}, done: make(chan struct{})}
	for _, t := range s.Targets {
		for _, src := range t.Sources {
			link.aliases[t.key(src)] = src.alias
		}
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.tally != nil && (s.digest == "" || pool.digest != s.digest) {
		pool.discard()
	}
	if pool.tally == nil {
		pool.digest = s.digest
		pool.tally = newTally()
		link.tally = pool.tally
		pool.restorePages(link)
	} else {
		link.tally = pool.tally
	}
	if pool.interval > 0 {
		link.tally.cycle.interval = pool.interval
	}
	if pool.tracking {
		link.tally.start(s.resources)
	}
	for key, idx := range pool.sources {
		link.tally.addBrowserRoot(key.source, idx.alias)
	}
	pool.link = link
	link.tally.kick()
	pool.wg.Go(func() { pool.send(link) })
	pool.wg.Go(func() {
		err := pool.receive(link)
		pool.mu.Lock()
		if pool.link != link {
			pool.mu.Unlock()
			return
		}
		conn := pool.disconnect()
		pool.mu.Unlock()
		conn.Close()
		log.Printf("节点目录复查中断，等待重连：%v", err)
	})
}

func (pool *workerIndexes) restorePages(link *indexLink) {
	if pool.sources == nil {
		pool.sources = map[mountKey]*mountIndex{}
	}
	for key, prev := range pool.sources {
		if link.aliases[key] == "" {
			delete(pool.sources, key)
			continue
		}
		pool.sources[key] = link.browse(key, prev.restore)
	}
}

func (pool *workerIndexes) discard() {
	pool.tally = nil
	pool.digest = ""
	for _, idx := range pool.sources {
		idx.fail("节点挂载正在重新连接")
	}
}

func (pool *workerIndexes) detach() net.Conn {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.discard()
	return pool.disconnect()
}

func (pool *workerIndexes) lostHelper() net.Conn {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.disconnect()
}

func (pool *workerIndexes) disconnect() net.Conn {
	link := pool.link
	if link == nil {
		return nil
	}
	close(link.done)
	pool.link = nil
	if pool.tally != nil {
		pool.tally.interrupt()
	}
	return link.conn
}

func (link *indexLink) browse(key mountKey, restore []string) *mountIndex {
	idx := newMountIndex()
	idx.alias, idx.tally = link.aliases[key], link.tally
	idx.restore = restore
	idx.resume = map[string][]string{}
	for _, path := range restore {
		parent, _ := filepath.Split(path)
		parent = strings.TrimSuffix(parent, "/")
		idx.resume[parent] = append(idx.resume[parent], path)
	}
	link.tally.views = append(link.tally.views, idx)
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
		case <-link.tally.wake:
		case <-next:
			next = nil
			pool.mu.Lock()
			if pool.link != link {
				pool.mu.Unlock()
				return
			}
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
		return nil, fmt.Errorf("Docker 未返回采集容器完整 ID")
	}
	listener.SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := listener.AcceptUnix()
	if err == nil {
		var running *workspaceSession
		running, err = node.existing(ctx, owner)
		if err == nil && (running == nil || running.Session != id || running.digest != plan.digest) {
			err = fmt.Errorf("节点运维容器身份或挂载与启动计划不符")
		}
		if err != nil {
			conn.Close()
		}
	} else {
		err = fmt.Errorf("运维容器未连接到 worker：%w", err)
	}
	if err != nil {
		_, _ = node.docker(context.Background(), "rm", "-f", id)
		return nil, err
	}
	s := &workspaceSession{Session: id, Targets: plan.targets, digest: plan.digest, resources: plan.resources}
	node.indexes.attach(s, conn)
	node.current.Store(s)
	return s, nil
}

// Start reconnects the shared process. Configured workers start accounting
// immediately, even before a browser opens the storage page.
func (h *Handler) Start(parent context.Context, report func(bool, error)) {
	node := &h.workspaceNode
	ctx, cancel := context.WithCancel(parent)
	node.cancel = cancel
	node.stopped = make(chan struct{})
	go func() {
		defer close(node.stopped)
		backoff := time.Second
		for ctx.Err() == nil {
			done := node.indexes.done()
			if done == nil {
				_, _, err := h.manageWorkspace(ctx, "worker", workspaceRequest{Action: "start"})
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					report(false, err)
					log.Printf("节点只读运维容器暂不可用：%v", err)
				}
				done = node.indexes.done()
			}
			if done != nil {
				since := time.Now()
				report(true, nil)
				select {
				case <-ctx.Done():
					return
				case <-done:
					report(false, nil)
				}
				if time.Since(since) >= time.Minute {
					backoff = time.Second
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, time.Minute)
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
			log.Printf("关闭采集容器：%v", err)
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
