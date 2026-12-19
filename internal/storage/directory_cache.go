package storage

import (
	"container/list"
	"context"
	"io"
	"os"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// Only a live watch can validate a listing. Bound memory independently of
// the size of the tree and keep only active writers in large directories.
const (
	cacheBudget  = 16384
	listingLimit = 2048
	writerLimit  = 32
)

type cachedDirectory struct {
	recency *list.Element
	sample  tallySample
	rows    map[string]diskStat
	writers map[string]bool
	partial bool
}

type directoryCache struct {
	dirs map[int]*cachedDirectory
	lru  list.List
	used int
}

func (d *cachedDirectory) cost() int {
	return 1 + len(d.rows) + len(d.writers) + len(d.sample.Dirs) + len(d.sample.Links)
}

func (c *directoryCache) drop(wd int) {
	if d := c.dirs[wd]; d != nil {
		c.used -= d.cost()
		c.lru.Remove(d.recency)
		delete(c.dirs, wd)
	}
}

func (c *directoryCache) reserve(cost int) {
	for c.used+cost > cacheBudget {
		c.drop(c.lru.Back().Value.(int))
	}
	c.used += cost
}

func (c *directoryCache) save(wd int, d *cachedDirectory) {
	c.drop(wd)
	cost := d.cost()
	if wd < 0 || d.sample.Failed || cost > cacheBudget/2 {
		return
	}
	if c.dirs == nil {
		c.dirs = make(map[int]*cachedDirectory)
	}
	c.reserve(cost)
	d.recency = c.lru.PushFront(wd)
	c.dirs[wd] = d
}

func (c *directoryCache) change(wd int, mask uint32, name string) {
	if name == "" || mask&^(unix.IN_MODIFY|unix.IN_CLOSE_WRITE) != 0 {
		c.drop(wd)
		return
	}
	d := c.dirs[wd]
	if d == nil {
		d = &cachedDirectory{partial: true}
		c.save(wd, d)
	}
	if d.writers[name] {
		return
	}
	if len(d.writers) >= writerLimit {
		c.drop(wd)
		return
	}
	c.lru.MoveToFront(d.recency)
	c.reserve(1)
	if d.writers == nil {
		d.writers = map[string]bool{}
	}
	d.writers[name] = true
}

func (d *cachedDirectory) replace(next diskStat) bool {
	old := d.rows[next.Name]
	if old.Kind != "file" || old.Linked || next.Kind != "file" || next.Linked || next.Inode != old.Inode {
		return false
	}
	d.sample.Direct += next.Bytes - old.Bytes
	d.rows[next.Name] = next
	return true
}

func (d *cachedDirectory) refresh(fd int) bool {
	for name := range d.writers {
		if _, ok := d.rows[name]; !ok || !d.replace(statEntry(fd, name)) {
			return false
		}
	}
	return true
}

// Reuse the stat already collected by an interactive watch.
func (c *directoryCache) observed(wd int, e diskStat) {
	if d := c.dirs[wd]; d != nil && d.writers[e.Name] && d.replace(e) {
		delete(d.writers, e.Name)
		c.used--
	}
}

func (d *cachedDirectory) activeFiles() map[string]bool {
	names := d.writers
	if d.partial && len(d.rows) > 0 {
		if names == nil {
			names = make(map[string]bool)
		}
		for name := range d.rows {
			if len(names) >= writerLimit {
				break
			}
			names[name] = true
		}
	}
	return names
}

func (d *cachedDirectory) remember(e diskStat, writers map[string]bool) {
	d.sample.include(e)
	if !d.partial && len(d.rows) == listingLimit {
		d.partial = true
		rows := make(map[string]diskStat, len(writers))
		for name := range writers {
			if e, ok := d.rows[name]; ok {
				rows[name] = e
			}
		}
		d.rows = rows
	}
	if !d.partial || writers[e.Name] {
		d.rows[e.Name] = e
	}
}

type directoryView struct {
	watcher *diskWatcher
	dir     *watchedDirectory
}

func (v *directoryView) publish(rows []diskStat) error {
	return v.watcher.publishEntries(v.dir, rows)
}

func (m *indexMonitor) enumerate(ctx context.Context, dir *os.File, wd int, skip []string, view *directoryView) (tallySample, error) {
	fd := int(dir.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return tallySample{Watch: wd}, err
	}
	if view != nil {
		if err := view.publish([]diskStat{entryStat(".", &st)}); err != nil {
			return tallySample{}, err
		}
	}
	s, err := m.cache.read(ctx, dir, wd, skip, view)
	s.Direct += st.Blocks * 512
	s.Watch = wd
	return s, err
}

func (c *directoryCache) read(ctx context.Context, dir *os.File, wd int, skip []string, view *directoryView) (tallySample, error) {
	cacheable := wd >= 0 && len(skip) == 0
	var writers map[string]bool
	if prev := c.dirs[wd]; cacheable && prev != nil {
		if (view == nil || !prev.partial) && prev.refresh(int(dir.Fd())) {
			c.lru.MoveToFront(prev.recency)
			c.used -= len(prev.writers)
			prev.writers = nil
			if view != nil && len(prev.rows) > 0 {
				rows := make([]diskStat, 0, len(prev.rows))
				for _, row := range prev.rows {
					rows = append(rows, row)
				}
				return prev.sample, view.publish(rows)
			}
			return prev.sample, nil
		}
		c.drop(wd)
		writers = prev.activeFiles()
	}
	d := &cachedDirectory{partial: !cacheable}
	if cacheable {
		d.rows = map[string]diskStat{}
	}
	err := d.walk(ctx, dir, skip, writers, view)
	if err == nil && cacheable {
		c.save(wd, d)
	}
	return d.sample, err
}

func (d *cachedDirectory) walk(ctx context.Context, dir *os.File, skip []string, writers map[string]bool, view *directoryView) error {
	fd := int(dir.Fd())
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := dir.Readdirnames(256)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		var rows []diskStat
		if view != nil {
			rows = make([]diskStat, 0, len(names))
		}
		for _, name := range names {
			if slices.Contains(skip, name) {
				continue
			}
			e := statEntry(fd, name)
			d.remember(e, writers)
			if view != nil {
				rows = append(rows, e)
			}
		}
		if view != nil {
			if err := view.publish(rows); err != nil {
				return err
			}
		}
		if len(names) == 256 {
			time.Sleep(4 * time.Millisecond)
		}
	}
}
