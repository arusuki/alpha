package storage

import (
	"bufio"
	"context"
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"os"
)

// Keep at most one open directory per slot. A wide directory resumes on
// its original descriptor, including on filesystems with opaque cookies.
type indexMonitor struct {
	dirs [cursorCount]*os.File
}

func (m *indexMonitor) run(ctx context.Context, conn net.Conn) error {
	defer func() {
		for _, d := range m.dirs {
			if d != nil {
				d.Close()
			}
		}
	}()
	decoder := gob.NewDecoder(bufio.NewReader(conn))
	buffer := bufio.NewWriterSize(conn, 256*1024)
	encoder := gob.NewEncoder(buffer)
	for {
		var paths []tallyPath
		if err := decoder.Decode(&paths); err != nil {
			return err
		}
		if len(paths) == 0 || len(paths) > scanSlots {
			return fmt.Errorf("无效的统计批次")
		}
		samples := make([]tallySample, len(paths))
		for i, p := range paths {
			if err := ctx.Err(); err != nil {
				return err
			}
			if p.Slot < 0 || p.Slot >= cursorCount || (m.dirs[p.Slot] != nil) != p.Resume {
				return fmt.Errorf("无效的统计游标")
			}
			samples[i] = m.sample(p)
		}
		if err := encoder.Encode(samples); err != nil {
			return err
		}
		if err := buffer.Flush(); err != nil {
			return err
		}
	}
}

func surveyWorkspace(ctx context.Context) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: indexSocket, Net: "unix"})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var monitor indexMonitor
	if err = monitor.run(ctx, conn); err == io.EOF {
		return nil
	}
	return err
}
