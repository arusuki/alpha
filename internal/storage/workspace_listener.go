package storage

import (
	"bufio"
	"context"
	"encoding/gob"
	"encoding/json"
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
	starts   chan indexRequest
	commands chan indexRequest
	keys     map[string]mountKey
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
		idx = newMountIndex()
		idx.alias, idx.commands = link.aliases[key], link.commands
		pool.sources[key] = idx
		link.starts <- indexRequest{Alias: idx.alias, Start: true}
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
	link := &indexLink{tally: newTally(), session: s.Session, conn: conn, keys: map[string]mountKey{}, aliases: map[mountKey]string{}, done: make(chan struct{})}
	for _, t := range s.Targets {
		for _, src := range t.Sources {
			key := t.key(src)
			link.aliases[key] = src.Alias
			link.keys[src.Alias] = key
		}
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	link.starts = make(chan indexRequest, len(link.aliases))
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
		idx := newMountIndex()
		idx.alias, idx.commands, idx.restore = alias, link.commands, prev.restore
		pool.sources[key] = idx
		link.starts <- indexRequest{Alias: alias, Start: true, Restore: idx.restore}
	}
	if pool.tracking {
		link.tally.start(s.resources)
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
		log.Printf("节点目录监听中断：%v", err)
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

func (pool *workerIndexes) send(link *indexLink) {
	var next <-chan time.Time
	encoder := json.NewEncoder(link.conn)
	for {
		var req indexRequest
		select {
		case <-link.done:
			return
		case <-link.tally.wake:
			if next == nil {
				next = time.After(60 * time.Millisecond)
			}
			continue
		case <-next:
			next = nil
			pool.mu.Lock()
			req.Tally = link.tally.next()
			pool.mu.Unlock()
			if req.Tally == nil {
				continue
			}
		case req = <-link.starts:
		case req = <-link.commands:
		}
		if encoder.Encode(req) != nil {
			link.conn.Close()
			return
		}
	}
}

func (pool *workerIndexes) receive(link *indexLink) error {
	decoder := gob.NewDecoder(bufio.NewReaderSize(link.conn, 256*1024))
	for {
		var batch diskBatch
		if err := decoder.Decode(&batch); err != nil {
			return err
		}
		if err := pool.consume(link, batch); err != nil {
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

func (pool *workerIndexes) consume(link *indexLink, b diskBatch) error {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.link != link {
		return net.ErrClosed
	}
	if len(b.Dirty) != 0 {
		link.tally.invalidate(b.Dirty)
		return nil
	}
	if len(b.Tally) != 0 {
		if !link.tally.complete(b.Tally) {
			return fmt.Errorf("目录用量响应与请求不符")
		}
		for dir := range link.tally.affected {
			key, ok := link.keys[dir.root().name]
			if idx := pool.sources[key]; ok && idx != nil && !dir.dead {
				idx.refreshBranch(dir)
			}
		}
		clear(link.tally.affected)
		return nil
	}
	key := link.keys[b.Alias]
	idx := pool.sources[key]
	if idx == nil || idx.alias != b.Alias {
		return fmt.Errorf("监听来源无效")
	}
	if b.Failure != "" {
		idx.fail(b.Failure)
		return nil
	}
	refresh := idx.publish(b)
	if b.Commit && (refresh || b.Response != "") {
		root := link.tally.roots[key.source]
		if b.Response != "" && root != nil && root.gaps > 0 {
			idx.mu.Lock()
			link.tally.foreground(root, idx.tree.root)
			idx.mu.Unlock()
			link.tally.kick()
		}
		if refresh {
			idx.rollup(root)
		}
	}
	return nil
}
