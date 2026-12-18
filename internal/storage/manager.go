package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type Manager struct {
	db        *Store
	mu        sync.Mutex
	lockfile  *os.File
	process   *exec.Cmd
	jobID     string
	logfile   *os.File
	done      chan error
	stop      chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
	requests  chan *scanRequest
	command   func(string, string) *exec.Cmd
}

func NewManager(db *Store) (*Manager, error) {
	lock, err := db.LockService()
	if err != nil {
		return nil, err
	}
	m := &Manager{db: db, lockfile: lock, requests: make(chan *scanRequest), stop: make(chan struct{}), stopped: make(chan struct{})}
	leases, _ := filepath.Glob(filepath.Join(db.Directory, "results", "*", "scan-helper.json"))
	for _, lease := range leases {
		if err := cleanupHelperLease(lease); err != nil {
			log.Printf("cleanup previous scan helper: %v", err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		lock.Close()
		return nil, err
	}
	m.command = func(directory, id string) *exec.Cmd {
		return exec.Command(executable, "worker", directory, id, strconv.Itoa(os.Getpid()))
	}
	if err = db.changeJob(jobChange{status: "interrupted"}); err != nil {
		lock.Close()
		return nil, err
	}
	go m.loop()
	return m, nil
}

// The manager loop owns worker lifecycle changes. HTTP callers wait for
// admission or cancellation, never for the scan itself.
type scanRequest struct {
	action, actor, trigger, id, path string
	revision                         int64
	depth                            int
	done                             chan struct{}
	result                           object
	err                              error
}

func (m *Manager) submit(req scanRequest) (object, error) {
	req.done = make(chan struct{})
	select {
	case <-m.stop:
		return nil, httpapi.NewError(503, "服务正在关闭")
	case m.requests <- &req:
		<-req.done
		return req.result, req.err
	}
}

func (m *Manager) Start(actor, trigger string) (object, error) {
	return m.submit(scanRequest{action: "start", actor: actor, trigger: trigger})
}

func (m *Manager) Cancel(id, actor string) (object, error) {
	return m.submit(scanRequest{action: "cancel", actor: actor, id: id})
}

func (m *Manager) handle(req *scanRequest) (object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.reapLocked(); err != nil {
		return nil, err
	}
	switch req.action {
	case "start":
		settings, err := m.db.config()
		if err != nil {
			return nil, err
		}
		return m.startPlanLocked(req.actor, req.trigger, scanPlan{Config: settings.Value})
	case "expand":
		return m.expandLocked(req)
	case "cancel":
		return m.cancelLocked(req.id, req.actor)
	case "delete":
		return m.deleteLocked(req.id, req.actor)
	default:
		return nil, fmt.Errorf("未知扫描操作 %q", req.action)
	}
}

type scanPlan struct {
	Config
	BaseJobID       string `json:"base_job_id,omitempty"`
	BaseRevision    int64  `json:"base_revision,omitempty"`
	IncrementalPath string `json:"incremental_path,omitempty"`
}

func (m *Manager) startPlanLocked(actor, trigger string, plan scanPlan) (object, error) {
	if m.process != nil {
		return nil, httpapi.NewError(409, "已有扫描正在执行，请等待完成或取消当前任务")
	}
	id, err := m.db.queueJob(actor, trigger, plan)
	if err != nil {
		return nil, err
	}
	directory := filepath.Join(m.db.Directory, "results", id)
	fail := func(cause error) (object, error) {
		if m.logfile != nil {
			m.logfile.Close()
			m.logfile = nil
		}
		if updateErr := m.db.changeJob(jobChange{id: id, status: "failed", failure: cause.Error()}); updateErr != nil {
			return nil, updateErr
		}
		return nil, httpapi.NewError(500, "无法启动扫描进程")
	}
	if err = os.MkdirAll(directory, 0o700); err != nil {
		return fail(err)
	}
	m.logfile, err = os.OpenFile(filepath.Join(directory, "worker.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fail(err)
	}
	cmd := m.command(m.db.Directory, id)
	// Apply to this job's isolated process before runtime initialization, covering
	// host scans, discovery and summarization without changing the web service.
	cmd.Env = append(cmd.Environ(), "GOMAXPROCS="+strconv.Itoa(plan.Config.scanParallelism()))
	// Mirror worker output to the server's stderr so scan failures and other
	// worker diagnostics are visible on the console, not only in this job's
	// worker.log.
	cmd.Stdout = io.MultiWriter(m.logfile, os.Stderr)
	cmd.Stderr = io.MultiWriter(m.logfile, os.Stderr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err = cmd.Start(); err != nil {
		return fail(err)
	}
	m.process = cmd
	m.jobID = id
	m.done = make(chan error, 1)
	done := m.done
	go func() { done <- cmd.Wait() }()
	return m.db.job(id)
}

func (m *Manager) reapLocked() error {
	if m.process == nil {
		return nil
	}
	select {
	case err := <-m.done:
		return m.finishLocked(err)
	default:
		return nil
	}
}

func (m *Manager) finishLocked(waitErr error) error {
	// Reap descendants left by a failed or forcibly terminated worker.
	if err := syscall.Kill(-m.process.Process.Pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		log.Printf("stop worker descendants: %v", err)
	}
	if err := cleanupHelperLease(filepath.Join(m.db.Directory, "results", m.jobID, "scan-helper.json")); err != nil {
		log.Printf("cleanup scan helper: %v", err)
	}
	var status string
	err := m.db.SQL.QueryRow("SELECT status FROM jobs WHERE id=?", m.jobID).Scan(&status)
	switch status {
	case "cancelling":
		err = m.db.changeJob(jobChange{id: m.jobID, status: "cancelled"})
	case "queued", "running":
		err = m.db.changeJob(jobChange{id: m.jobID, status: "failed", failure: fmt.Sprintf("扫描进程异常退出（%v）", waitErr)})
	}
	if err != nil {
		m.done <- waitErr
		return err
	}
	if m.logfile != nil {
		m.logfile.Close()
		m.logfile = nil
	}
	if status != "completed" {
		for _, pattern := range []string{"snapshot.json", ".scan-*.json"} {
			paths, _ := filepath.Glob(filepath.Join(m.db.Directory, "results", m.jobID, pattern))
			for _, p := range paths {
				if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
					log.Printf("remove unpublished result: %v", err)
				}
			}
		}
	}
	m.process = nil
	m.jobID = ""
	m.done = nil
	return nil
}
func activeStatus(s string) bool { return s == "queued" || s == "running" || s == "cancelling" }
func (m *Manager) cancelLocked(id, actor string) (object, error) {
	if m.process == nil || m.jobID != id {
		return nil, httpapi.NewError(409, "任务已结束，无法取消")
	}
	err := m.db.changeJob(jobChange{id: id, actor: actor, status: "cancelling"})
	if err != nil {
		return nil, err
	}
	if err = syscall.Kill(-m.process.Process.Pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
		return nil, err
	}
	select {
	case waitErr := <-m.done:
		err = m.finishLocked(waitErr)
	case <-time.After(2 * time.Second):
		if killErr := syscall.Kill(-m.process.Process.Pid, syscall.SIGKILL); killErr != nil && killErr != syscall.ESRCH {
			return nil, killErr
		}
		err = m.finishLocked(<-m.done)
	}
	if err != nil {
		return nil, err
	}
	return m.db.job(id)
}

func (m *Manager) tick() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.reapLocked(); err != nil {
		return err
	}
	if m.process != nil {
		return nil
	}
	s, err := m.db.config()
	if err != nil {
		return err
	}
	if err = m.pruneLocked(s.Value.RetainRecords); err != nil {
		return err
	}
	due, err := m.db.scheduleDue(s.Value, time.Now())
	if err != nil {
		return err
	}
	if due {
		_, err = m.startPlanLocked("scheduler", "scheduled", scanPlan{Config: s.Value})
		return err
	}
	return nil
}

func (m *Manager) loop() {
	defer close(m.stopped)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case req := <-m.requests:
			req.result, req.err = m.handle(req)
			close(req.done)
		case <-ticker.C:
			if err := m.tick(); err != nil {
				log.Printf("Scan manager: %v", err)
			}
		}
	}
}

func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		close(m.stop)
		<-m.stopped
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.process != nil {
			if _, err := m.cancelLocked(m.jobID, "service-shutdown"); err != nil {
				log.Printf("stop scan: %v", err)
				if m.process != nil {
					syscall.Kill(-m.process.Process.Pid, syscall.SIGKILL)
					m.finishLocked(<-m.done)
				}
			}
		}
		m.lockfile.Close()
	})
}

func RunWorker(ctx context.Context, directory, id string, parent int) error {
	if syscall.Getpgrp() != os.Getpid() {
		return fmt.Errorf("worker must run in its own process group")
	}
	ctx = context.WithValue(ctx, workerProcessGroup{}, true)
	ctx = context.WithValue(ctx, helperLeaseKey{}, filepath.Join(directory, "results", id, "scan-helper.json"))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			if os.Getppid() != parent {
				// The group is platform-owned; also stop any Docker descendants.
				syscall.Kill(-os.Getpid(), syscall.SIGKILL)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	db, err := openWorkerStore(directory)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	var raw string
	if err = db.SQL.QueryRow("SELECT config FROM jobs WHERE id=?", id).Scan(&raw); err != nil {
		return err
	}
	var plan scanPlan
	if err = json.Unmarshal([]byte(raw), &plan); err != nil {
		return err
	}
	if err = db.changeJob(jobChange{id: id, status: "running"}); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	worker := scanWorker{db: db, id: id, plan: plan}
	err = worker.scan(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		message := err.Error()
		if len(message) > 4000 {
			message = message[:4000]
		}
		log.Printf("扫描失败 [%s] %s", id, message)
		if updateErr := db.changeJob(jobChange{id: id, status: "failed", failure: message}); updateErr != nil && !errors.Is(updateErr, context.Canceled) {
			return fmt.Errorf("%v; record failure: %w", err, updateErr)
		}
	}
	return err
}

func openWorkerStore(directory string) (*Store, error) {
	base, err := platform.OpenExistingDatabase(directory, false)
	if err != nil {
		return nil, err
	}
	version, role, err := base.DatabaseIdentity()
	if err == nil && (version != platform.DatabaseVersion || role != "worker") {
		err = fmt.Errorf("扫描进程需要当前版本的 worker 数据库，已有数据未修改")
	}
	if err != nil {
		base.SQL.Close()
		return nil, err
	}
	return NewStore(base), nil
}

func (w scanWorker) scan(ctx context.Context) error {
	c := w.plan.Config
	c.Exclude = append(c.Exclude, w.db.Directory)
	events := scanProgress{db: w.db, id: w.id, last: object{}}
	progress := events.reporter(ctx)
	var previous, result *Snapshot
	var err error
	if w.plan.BaseJobID != "" {
		previous, err = w.db.readSnapshot(w.plan.BaseJobID)
		if err != nil {
			return err
		}
		if previous.Revision != w.plan.BaseRevision {
			return fmt.Errorf("扫描记录已更新，增量任务未执行")
		}
		result, err = expandDirectory(ctx, previous, c, w.plan.IncrementalPath, progress)
	} else {
		socket, socketErr := platform.RootlessControlSocket(w.db.SQL)
		if socketErr != nil {
			return socketErr
		}
		result, err = buildSnapshot(context.WithValue(ctx, rootlessSocketKey{}, socket), c, progress)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	last := events.last
	last["phase"], last["path"] = "completed", "扫描完成"
	last["current_containers"] = []scanContainer{}
	if previous == nil {
		if err := atomicWrite(filepath.Join(w.db.Directory, "results", w.id, "snapshot.json"), result); err != nil {
			return err
		}
		last["entries"], last["allocated"], last["errors"] = result.Scan["visited_entries"], result.Tree.Allocated, result.Tree.Errors
	} else {
		last["record_allocated"] = result.Tree.Allocated
	}
	return w.publish(ctx, previous, result, last)
}
