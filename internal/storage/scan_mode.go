package storage

import (
	"context"
	"runtime"
	"time"
)

// NumCPU reflects the CPUs available to the process at startup, including CPU
// affinity. Do not inherit the web service's GOMAXPROCS as a scan mode setting.
func (c Config) scanParallelism() int {
	return scanModeParallelism(c.ScanMode, runtime.NumCPU())
}

func scanModeParallelism(mode string, available int) int {
	available = max(1, available)
	if mode == "fast" {
		return available
	}
	return 1
}

// Linux counts OS threads against the container PID limit. Reserve room beyond
// runnable Go threads for GC, runtime services and threads blocked in I/O.
func helperPIDLimit(parallelism int) int {
	return max(128, 4*parallelism+32)
}

// Pace metadata reads across the whole job. A single ticker cannot accumulate
// a backlog when an individual read is slow.
const (
	scanBatchEntries  = 256
	scanBatchInterval = 10 * time.Millisecond
)

func (s *Scanner) finishBatch(ctx context.Context, path string, ticks <-chan time.Time) error {
	if s.Visited%scanBatchEntries != 0 {
		return nil
	}
	if ticks != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
		}
	}
	return s.report(path, false)
}
