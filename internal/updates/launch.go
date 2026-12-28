package updates

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/updater"
)

type commandRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *stateStore) updatePlan(tag string) updater.ServicePlan {
	p := s.resultPlan(tag)
	p.Arguments = append([]string(nil), os.Args[1:]...)
	p.ServicesOnly = s.role == "worker" && tag == buildinfo.Version
	r := s.state.Release
	p.Published = r != nil && r.Tag == tag && r.Repo == p.Repo && (!r.Prerelease || p.Prerelease)
	return p
}

func checkRecovery(executable string) error {
	if _, err := os.Stat(filepath.Join(filepath.Dir(executable), ".alpha-update-pending")); !os.IsNotExist(err) {
		return httpapi.NewError(409, "上次更新需要人工恢复，请检查 .alpha-update-pending")
	}
	return nil
}

func preflightUpdater(ctx context.Context, p updater.ServicePlan) error {
	if p.Tag != "" {
		if err := updater.ValidateTag(p.Tag); err != nil {
			return httpapi.NewError(400, err.Error())
		}
	}
	info, err := os.Lstat(p.Command)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return httpapi.NewError(400, "更新器不存在或不可执行，请检查绝对路径和服务账号权限")
	}
	if err := updater.ValidateTag(buildinfo.Version); err != nil {
		return httpapi.NewError(409, "当前程序没有受支持的 release 版本，不能自动更新")
	}
	if filepath.Base(p.Executable) != "project-alpha" {
		return httpapi.NewError(409, "服务程序必须以 project-alpha 名称安装")
	}
	cmd := exec.CommandContext(ctx, p.Command, "--service-protocol")
	cmd.WaitDelay = 250 * time.Millisecond
	output, err := cmd.Output()
	if err != nil || ctx.Err() != nil || strings.TrimSpace(string(output)) != fmt.Sprint(updater.ServiceProtocol) {
		return httpapi.NewError(409, fmt.Sprintf("更新器不支持容器更新协议 v%d，请先安装新版 alpha-updater", updater.ServiceProtocol))
	}
	return checkRecovery(p.Executable)
}

func (m *Manager) Trigger(tag string) error { return m.launch(tag, false) }

func (m *Manager) launch(tag string, automatic bool) error {
	for attempt := 0; ; attempt++ {
		m.mu.Lock()
		plan, err := m.reserve(tag, automatic)
		if plan == nil {
			m.mu.Unlock()
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		run := &commandRun{cancel: cancel, done: make(chan struct{})}
		m.preflight = run
		m.mu.Unlock()

		err = preflightUpdater(ctx, *plan)
		cancel()

		m.mu.Lock()
		m.preflight = nil
		close(run.done)
		if m.closed {
			m.mu.Unlock()
			return httpapi.NewError(503, "服务正在关闭")
		}
		// Settings are frozen during preflight; a new publication may supersede this tag.
		if automatic && m.store.state.Release.Tag != plan.Tag {
			if attempt == 0 {
				m.mu.Unlock()
				continue
			}
			m.scheduleRetry(time.Second)
			m.mu.Unlock()
			return nil
		}
		if err == nil {
			err = m.startPreparation(*plan)
		}
		if err != nil {
			m.store.recordResult(*plan, err)
			if automatic && m.retry.backoff(*plan) && m.retry.journal.Attempts < updater.MaxPreparationAttempts {
				m.scheduleRetry(time.Until(m.retry.journal.Next))
			}
		}
		m.mu.Unlock()
		return err
	}
}

func (m *Manager) startPreparation(p updater.ServicePlan) error {
	next := m.store.state
	next.Error = ""
	if err := m.store.commit(next); err != nil {
		return err
	}
	if err := updater.WriteJSON(filepath.Join(p.Directory, "update-service.json"), p); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	m.preparation = &commandRun{cancel: cancel, done: make(chan struct{})}
	m.plan = &p
	go m.prepare(ctx, m.preparation, p, m.store.githubToken(), m.store.state.Config.Proxy)
	return nil
}

func runPreparation(ctx context.Context, p updater.ServicePlan, token, proxy string) (*updater.ServicePlan, error) {
	path := filepath.Join(p.Directory, "update-service.json")
	cmd := exec.CommandContext(ctx, p.Command, "_prepare", path)
	// All managed updates use the control's token, including an explicit clear.
	// Keep it out of command arguments and the persisted handoff plan.
	cmd.Env = append(os.Environ(), "GH_TOKEN="+token, "GITHUB_TOKEN=", updater.PrepareProxyEnv+"="+proxy)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		message := strings.TrimSpace(updater.RedactDownload(stderr.String(), proxy, token))
		return nil, fmt.Errorf("准备更新失败: %w: %s", err, message)
	}
	return updater.ReadServicePlan(path)
}

func (m *stateStore) confirmPreparation(p updater.ServicePlan, prepared *updater.PreparedUpdate) error {
	next := m.state
	if prepared != nil {
		next.Attempted = prepared.Tag
	} else if p.Tag != "" {
		next.Attempted = p.Tag
	}
	if err := m.commit(next); err != nil {
		return err
	}
	if p.ServicesOnly && prepared != nil {
		return updater.MarkServicesAttempted(m.directory, p.Tag)
	}
	return nil
}

func (m *Manager) prepare(ctx context.Context, run *commandRun, p updater.ServicePlan, token, proxy string) {
	defer close(run.done)
	defer run.cancel()

	prepared, err := runPreparation(ctx, p, token, proxy)

	m.mu.Lock()
	if err == nil && (ctx.Err() != nil || m.closed) {
		err = fmt.Errorf("更新准备已取消")
	}

	if err == nil {
		err = m.store.confirmPreparation(p, prepared.Prepared)
	}
	if err == nil && prepared.Prepared != nil {
		m.plan = prepared
		m.ready = true
		m.Requested <- struct{}{}
		m.mu.Unlock()
		return
	}
	m.plan = nil
	verifying := false
	if err == nil && m.store.role == "worker" {
		m.workspaceError = ""
		verifying = m.store.finishWorkspaceCheck(m.workspaceReady, "")
	}
	if err != nil && prepared != nil && prepared.Prepared != nil {
		os.RemoveAll(prepared.Prepared.Stage)
	}
	if !verifying {
		m.store.recordResult(p, err)
	}
	again := !m.closed && (err == nil || m.retry.backoff(p))
	m.mu.Unlock()
	if again {
		m.reevaluate()
	}
}
