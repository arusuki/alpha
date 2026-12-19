package storage

import (
	"bufio"
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type indexRequest struct {
	Alias   string
	Path    string
	Start   bool
	Restore []string
	Tally   *tallyRequest
}

// One poll loop owns all watches. Nested bind mounts can refer to the same
// inode, so an inotify descriptor can have several interested roots.
type indexMonitor struct {
	fd         int
	byID       map[int]map[*diskWatcher]*watchedDirectory
	roots      map[string]*diskWatcher
	output     *gob.Encoder
	buffer     *bufio.Writer
	scratch    []byte
	counted    map[int]bool
	dirty      map[int]bool
	watchLimit int
	cache      directoryCache
}

func (w *diskWatcher) emit(b diskBatch) error {
	b.Alias = w.root
	return w.output.Encode(b)
}

func (m *indexMonitor) command(ctx context.Context, line []byte) error {
	var req indexRequest
	if json.Unmarshal(line, &req) != nil || !validWorkspacePath(req.Path) {
		return fmt.Errorf("无效的索引目录")
	}
	if req.Tally != nil {
		if err := m.tally(ctx, req.Tally); err != nil {
			return err
		}
		return m.drain(ctx, nil, "")
	}
	w := m.roots[req.Alias]
	if req.Start {
		if w != nil {
			return fmt.Errorf("重复的监听来源")
		}
		w = &diskWatcher{root: req.Alias, indexMonitor: m}
		if err := w.start(ctx, req.Restore); err != nil {
			if w.rootDir != nil {
				w.remove(w.rootDir)
			}
			if err := w.emit(diskBatch{Failure: err.Error()}); err != nil {
				return err
			}
			return m.buffer.Flush()
		}
		m.roots[req.Alias] = w
	} else {
		if w == nil {
			return fmt.Errorf("未注册的监听来源")
		}
		if err := w.expand(ctx, req.Path, true); err != nil {
			return err
		}
	}
	return m.drain(ctx, w, "/"+req.Path)
}

func (m *indexMonitor) drain(ctx context.Context, requested *diskWatcher, response string) error {
	events := map[*diskWatcher]*watchEvents{}
	for start := time.Now(); time.Since(start) < 200*time.Millisecond; {
		n, err := unix.Read(m.fd, m.scratch)
		if err == unix.EAGAIN {
			break
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if err = m.collect(m.scratch[:n], events); err != nil {
			return err
		}
	}
	if len(m.dirty) != 0 {
		if err := m.notifyChanges(); err != nil {
			return err
		}
	}
	for w, event := range events {
		if err := w.reconcile(ctx, event.dirty); err != nil {
			return err
		}
		if w != requested {
			if err := w.commit(""); err != nil {
				return err
			}
		}
	}
	if requested != nil {
		return requested.commit(response)
	}
	return nil
}

func (m *indexMonitor) run(ctx context.Context, socket *os.File) error {
	input := bufio.NewReader(socket)
	fds := []unix.PollFd{{Fd: int32(m.fd), Events: unix.POLLIN}, {Fd: int32(socket.Fd()), Events: unix.POLLIN}}
	for ctx.Err() == nil {
		if input.Buffered() == 0 {
			if _, err := unix.Poll(fds, -1); err == unix.EINTR {
				continue
			} else if err != nil {
				return err
			}
		}
		if input.Buffered() != 0 || fds[1].Revents != 0 {
			line, err := input.ReadBytes('\n')
			if err != nil {
				return err
			}
			if err = m.command(ctx, line); err != nil {
				return err
			}
		} else {
			time.Sleep(90 * time.Millisecond)
			if err := m.drain(ctx, nil, ""); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func watchWorkspace(ctx context.Context) error {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: indexSocket, Net: "unix"})
	if err != nil {
		return err
	}
	socket, err := conn.File()
	conn.Close()
	if err != nil {
		return err
	}
	defer socket.Close()
	buffer := bufio.NewWriterSize(socket, 256*1024)
	m := indexMonitor{fd: fd, counted: map[int]bool{}, dirty: map[int]bool{}, watchLimit: accountWatchLimit(), byID: map[int]map[*diskWatcher]*watchedDirectory{}, roots: map[string]*diskWatcher{}, output: gob.NewEncoder(buffer), buffer: buffer, scratch: make([]byte, 128*1024)}
	if err = m.run(ctx, socket); err == io.EOF {
		return nil
	}
	return err
}
