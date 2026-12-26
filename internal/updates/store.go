package updates

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/credentials"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/updater"
)

const githubTokenKeyFile = "update-credentials.key"

type Config struct {
	Command          string `json:"command"`
	Proxy            string `json:"http_proxy"`
	Repo             string `json:"repo"`
	Prerelease       bool   `json:"prerelease"`
	Automatic        bool   `json:"automatic"`
	WebhookSecret    string `json:"webhook_secret,omitempty"`
	HasSecret        bool   `json:"has_webhook_secret,omitempty"`
	ClearSecret      bool   `json:"clear_webhook_secret,omitempty"`
	GitHubToken      string `json:"github_token,omitempty"`
	HasGitHubToken   bool   `json:"has_github_token,omitempty"`
	ClearGitHubToken bool   `json:"clear_github_token,omitempty"`
}
type Release struct {
	Delivery   string    `json:"delivery"`
	Repo       string    `json:"repo"`
	Tag        string    `json:"tag"`
	Published  time.Time `json:"published_at"`
	Prerelease bool      `json:"prerelease"`
}
type state struct {
	GitHubTokenCiphertext string    `json:"github_token_ciphertext,omitempty"`
	DeliveryError         string    `json:"delivery_error,omitempty"`
	Format                int       `json:"format"`
	Revision              int       `json:"revision"`
	Config                Config    `json:"config"`
	Release               *Release  `json:"release,omitempty"`
	Forwarded             bool      `json:"forwarded"`
	Outbox                []Release `json:"outbox,omitempty"`
	Seen                  []string  `json:"seen,omitempty"`
	Attempted             string    `json:"attempted,omitempty"`
	Error                 string    `json:"error,omitempty"`
}

type stateStore struct {
	directory, role, id, executable string
	state                           state
	reportError                     string
	reportFailedAt                  time.Time
}

var (
	repoPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	deliveryPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)
)

func (m *stateStore) load() error {
	m.state = state{Format: 1, Revision: 1, Config: Config{Command: filepath.Join(filepath.Dir(m.executable), "alpha-updater"), Repo: "arusuki/alpha"}}
	raw, err := os.ReadFile(m.filename())
	if err == nil {
		var saved state
		if err = json.Unmarshal(raw, &saved); err != nil {
			return fmt.Errorf("invalid update settings: %w; use a new data directory", err)
		}
		m.state = saved
		if m.state.Format != 1 || m.state.Revision < 1 {
			return fmt.Errorf("unsupported update settings format; use a new data directory")
		}
		if m.state.Config.GitHubToken != "" {
			return fmt.Errorf("unsupported plaintext GitHub token in update settings; use a new data directory")
		}
		if m.state.GitHubTokenCiphertext != "" {
			m.state.Config.GitHubToken, err = credentials.Decrypt(m.directory, githubTokenKeyFile, m.githubTokenPurpose(), m.state.GitHubTokenCiphertext)
			if err != nil {
				return fmt.Errorf("decrypt update GitHub token: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return m.state.Config.validate(m.role)
}

func (m *stateStore) clearCompletedError() error {
	if m.state.Error == "" {
		return nil
	}
	result, _ := m.readResult()
	if result.State != "completed" {
		return nil
	}
	next := m.state
	next.Error = ""
	return m.commit(next)
}

func (m *stateStore) filename() string { return filepath.Join(m.directory, "update-settings.json") }

func (m *stateStore) githubTokenPurpose() string {
	return "updates.github-token/" + m.role + "/" + m.id
}

func (m *stateStore) verifyGitHubTokenKey() error {
	if m.state.GitHubTokenCiphertext == "" {
		return nil
	}
	token, err := credentials.Decrypt(m.directory, githubTokenKeyFile, m.githubTokenPurpose(), m.state.GitHubTokenCiphertext)
	if err != nil {
		return fmt.Errorf("decrypt update GitHub token: %w", err)
	}
	if token != m.state.Config.GitHubToken {
		return fmt.Errorf("update GitHub token does not match stored ciphertext")
	}
	return nil
}

func (m *stateStore) commit(s state) error {
	// Verify the original key before any write, including a clear or rotation.
	// Never replace a missing key while there is still encrypted data.
	if err := m.verifyGitHubTokenKey(); err != nil {
		return err
	}
	if s.Config.GitHubToken == "" {
		s.GitHubTokenCiphertext = ""
	} else if s.Config.GitHubToken != m.state.Config.GitHubToken || m.state.GitHubTokenCiphertext == "" {
		var err error
		s.GitHubTokenCiphertext, err = credentials.Encrypt(m.directory, githubTokenKeyFile, m.githubTokenPurpose(), s.Config.GitHubToken, m.state.GitHubTokenCiphertext != "")
		if err != nil {
			return fmt.Errorf("encrypt update GitHub token: %w", err)
		}
	}
	persisted := s
	persisted.Config.GitHubToken = ""
	if err := updater.WriteJSON(m.filename(), persisted); err != nil {
		return err
	}
	m.state = s
	return nil
}

func (c Config) validate(role string) error {
	if !filepath.IsAbs(c.Command) || !repoPattern.MatchString(c.Repo) {
		return httpapi.NewError(400, "更新器必须是绝对路径，仓库必须为 owner/repo")
	}
	if c.Proxy != "" {
		u, e := url.Parse(c.Proxy)
		if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return httpapi.NewError(400, "HTTP 代理必须为 http:// 或 https:// 地址")
		}
	}
	if c.WebhookSecret != "" && (role != "registry" || len(c.WebhookSecret) < 32 || len(c.WebhookSecret) > 256) {
		return httpapi.NewError(400, "只有 registry 可设置 webhook secret，长度须为 32–256 字节")
	}
	if len(c.GitHubToken) > 4096 || strings.IndexFunc(c.GitHubToken, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return httpapi.NewError(400, "GitHub token 必须为不含空白的 ASCII 字符，且不超过 4096 字节")
	}
	return nil
}

func (m *stateStore) save(revision int, c Config) error {
	if revision != m.state.Revision {
		return httpapi.NewError(409, "更新设置已改变，请重新载入")
	}
	if c.ClearSecret {
		c.WebhookSecret = ""
	} else if c.WebhookSecret == "" {
		c.WebhookSecret = m.state.Config.WebhookSecret
	}
	c.HasSecret = false
	c.ClearSecret = false
	if m.role != "control" && (c.GitHubToken != "" || c.ClearGitHubToken) {
		return httpapi.NewError(400, "GitHub Token 由总控统一配置，不能为节点独立设置")
	}
	if c.ClearGitHubToken {
		c.GitHubToken = ""
	} else if c.GitHubToken == "" {
		c.GitHubToken = m.state.Config.GitHubToken
	}
	c.HasGitHubToken = false
	c.ClearGitHubToken = false
	if err := c.validate(m.role); err != nil {
		return err
	}
	s := m.state
	s.Config = c
	s.Revision++
	if c.Repo != m.state.Config.Repo {
		s.Release = nil
		s.Outbox = nil
		s.Seen = nil
		s.Forwarded = false
		s.Attempted = ""
		s.Error = ""
	}
	return m.commit(s)
}

func (m *stateStore) githubToken() string {
	if m.state.Config.GitHubToken != "" || m.role != "control" {
		return m.state.Config.GitHubToken
	}
	if token := os.Getenv("GH_TOKEN"); token != "" {
		return token
	}
	return os.Getenv("GITHUB_TOKEN")
}

func (m *stateStore) applyGitHubToken(token string) error {
	if m.role == "control" {
		return httpapi.NewError(403, "总控不接受下发的 GitHub Token")
	}
	c := m.state.Config
	c.GitHubToken = token
	if err := c.validate(m.role); err != nil {
		return err
	}
	if token == m.state.Config.GitHubToken {
		return m.verifyGitHubTokenKey()
	}
	s := m.state
	s.Config = c
	return m.commit(s)
}

func (m *stateStore) finishWorkspaceCheck(ready bool, detail string) bool {
	r, _ := m.readResult()
	if r.State != "verifying" {
		return false
	}
	var err error
	switch {
	case r.Tag != buildinfo.Version:
		err = fmt.Errorf("运维容器验收版本不符，预期 %s，运行中 %s", r.Tag, buildinfo.Version)
	case detail != "":
		err = fmt.Errorf("worker 已启动，节点运维容器启动检查失败：%s", detail)
	case !ready:
		return true
	}
	m.recordResult(m.resultPlan(r.Tag), err)
	return true
}

func (m *stateStore) readResult() (updater.ServiceResult, string) {
	var result updater.ServiceResult
	raw, err := os.ReadFile(filepath.Join(m.directory, "update-result.json"))
	if os.IsNotExist(err) {
		return result, m.state.Error
	}
	if err != nil {
		return result, "读取更新结果失败：" + err.Error()
	}
	if json.Unmarshal(raw, &result) != nil || !result.Valid() {
		return updater.ServiceResult{}, "更新结果文件无效，请检查 update-result.json 和 update.log"
	}
	return result, result.Error
}

func (m *stateStore) lastResult() (updater.ServiceResult, string) {
	result, detail := m.readResult()
	if m.reportError != "" && !result.Finished.After(m.reportFailedAt) {
		detail = m.reportError
	}
	return result, detail
}

func (m *stateStore) health(preparing, ready bool, pending int) map[string]any {
	var result updater.ServiceResult
	status, detail := "idle", ""
	switch {
	case preparing:
		status = "downloading"
		if ready {
			status = "restarting"
		}
	default:
		result, detail = m.lastResult()
		if result.State != "" {
			status = result.State
		}
		if detail != "" {
			status = "failed"
		}
	}
	var recovery *updater.RecoveryInstructions
	if status == "failed" {
		r := m.resultPlan(m.state.Attempted).Recovery()
		recovery = &r
		if result.Recovery != nil {
			recovery = result.Recovery
			// The recovery marker can be created or resolved after the result.
			recovery.RefreshPending()
		}
	}
	return map[string]any{"management_protocol": Protocol, "id": m.id, "mode": m.role, "version": buildinfo.Version, "healthy": true, "update_state": status, "release": m.state.Release, "error": detail, "result": result, "recovery": recovery, "pending_deliveries": pending, "delivery_error": m.state.DeliveryError}
}

func (m *stateStore) pending() *Release {
	if m.role == "registry" {
		if len(m.state.Outbox) == 0 {
			return nil
		}
		r := m.state.Outbox[0]
		return &r
	}
	if m.state.Release == nil || m.state.Forwarded {
		return nil
	}
	r := *m.state.Release
	return &r
}

func (m *stateStore) forwarded(r Release) error {
	s := m.state
	if m.role == "registry" {
		s.Outbox = append([]Release(nil), s.Outbox...)
		for i, event := range s.Outbox {
			if event.Delivery == r.Delivery {
				s.Outbox = append(s.Outbox[:i], s.Outbox[i+1:]...)
				s.DeliveryError = ""
				return m.commit(s)
			}
		}
		return nil
	}
	if s.Release != nil && s.Release.Delivery == r.Delivery {
		s.Forwarded = true
		return m.commit(s)
	}
	return nil
}

func (r Release) Validate() error {
	if !repoPattern.MatchString(r.Repo) || !deliveryPattern.MatchString(r.Delivery) || r.Published.IsZero() {
		return httpapi.NewError(400, "release 通知字段无效")
	}
	if err := updater.ValidateTag(r.Tag); err != nil {
		return httpapi.NewError(400, err.Error())
	}
	return nil
}

func (m *stateStore) receive(r Release) error {
	if r.Repo != m.state.Config.Repo {
		return httpapi.NewError(409, "release 仓库与更新设置不一致")
	}
	if m.role == "registry" {
		for _, id := range m.state.Seen {
			if id == r.Delivery {
				return nil
			}
		}
		if len(m.state.Outbox) >= 128 {
			return httpapi.NewError(503, "release 通知队列已满，请恢复 control 连接后在 GitHub 重投")
		}
		s := m.state
		s.Outbox = append(append([]Release(nil), s.Outbox...), r)
		s.Seen = append(append([]string(nil), s.Seen...), r.Delivery)
		if len(s.Seen) > 256 {
			s.Seen = s.Seen[len(s.Seen)-256:]
		}
		if (!r.Prerelease || s.Config.Prerelease) && (s.Release == nil || r.Published.After(s.Release.Published)) {
			s.Release = &r
			s.Error = ""
		}
		return m.commit(s)
	}
	if r.Prerelease && !m.state.Config.Prerelease {
		return nil
	}
	if old := m.state.Release; old != nil && (old.Delivery == r.Delivery || !r.Published.After(old.Published)) {
		return nil
	}
	s := m.state
	s.Release = &r
	s.Forwarded = false
	s.Error = ""
	return m.commit(s)
}

func (m *stateStore) resultPlan(tag string) updater.ServicePlan {
	c := m.state.Config
	return updater.ServicePlan{Format: 3, Command: c.Command, Executable: m.executable, Directory: m.directory, Role: m.role, Repo: c.Repo, Proxy: c.Proxy, Prerelease: c.Prerelease, Tag: tag}
}

func (m *stateStore) recordResult(p updater.ServicePlan, err error) {
	result := p.Result(err)
	if err != nil {
		file, e := os.OpenFile(filepath.Join(m.directory, "update.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if e == nil {
			_, e = fmt.Fprintf(file, "%s %s\n", result.Finished.Format(time.RFC3339), result.Error)
			file.Close()
		}
		if e != nil {
			result.Error += fmt.Sprintf("; 保存更新日志失败：%v", e)
		}
	}
	s := m.state
	s.Error = result.Error
	m.reportError = ""
	if e := updater.WriteJSON(filepath.Join(m.directory, "update-result.json"), result); e != nil {
		m.reportError = fmt.Sprintf("%s; 保存更新结果失败：%v", result.Error, e)
		m.reportFailedAt = result.Finished
		s.Error = m.reportError
	}
	if e := m.commit(s); e != nil {
		m.state.Error = s.Error
		log.Printf("保存更新状态失败: %v", e)
	}
}

func (m *stateStore) deliveryFailed(message string) error {
	if m.state.DeliveryError == message {
		return nil
	}
	s := m.state
	s.DeliveryError = message
	return m.commit(s)
}
