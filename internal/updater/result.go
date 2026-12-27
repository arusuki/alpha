package updater

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type RecoveryInstructions struct {
	Command     string `json:"command"`
	Note        string `json:"note"`
	LogPath     string `json:"log_path"`
	PendingPath string `json:"pending_path"`
	Required    bool   `json:"required"`
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

// Recovery commands contain paths and release selection, never credentials.
func (p ServicePlan) Recovery() RecoveryInstructions {
	args := []string{p.Command, "--role", p.Role, "--data-dir", p.Directory, "--bin-dir", filepath.Dir(p.Executable), "--repo", p.Repo}
	tag := p.Tag
	if p.Prepared != nil {
		tag = p.Prepared.Tag
	}
	if tag != "" {
		args = append(args, "--tag", tag)
	}
	if p.Prerelease {
		args = append(args, "--prerelease")
	}
	if p.ServicesOnly {
		args = append(args, "--services-only")
	}
	for i := range args {
		args[i] = shellQuote(args[i])
	}
	r := RecoveryInstructions{Command: strings.Join(args, " "), LogPath: filepath.Join(p.Directory, "update.log"), PendingPath: filepath.Join(filepath.Dir(p.Executable), ".alpha-update-pending"), Note: "在此目标节点使用原服务账号操作：先修复报告的问题并停止使用该数据目录的主程序，再执行命令；成功后按原配置启动主程序。updater 不调用 sudo，账号须有数据、安装目录及已部署服务的 Docker 访问权限。若提示需要人工恢复，先按日志和恢复记录核对数据库、二进制及容器，勿直接删除标记重试。"}
	r.Note += " 如需下载代理，请设置 HTTPS_PROXY 环境变量。"
	r.Note += " 如需 GitHub 认证，请通过 GH_TOKEN 环境变量提供，勿把 Token 写入命令参数。"
	r.RefreshPending()
	return r
}

func (r *RecoveryInstructions) RefreshPending() {
	_, err := os.Stat(r.PendingPath)
	r.Required = !os.IsNotExist(err)
}

func (r ServiceResult) Valid() bool {
	if r.State == "verifying" {
		return ValidateTag(r.Tag) == nil && r.Finished.IsZero() && r.Error == "" && r.Recovery == nil
	}
	return r.Tag == "" && !r.Finished.IsZero() && ((r.State == "completed" && r.Error == "" && r.Recovery == nil) || (r.State == "failed" && r.Error != ""))
}

func (p ServicePlan) Result(err error) ServiceResult {
	r := ServiceResult{State: "completed", Finished: time.Now().UTC()}
	if err == nil {
		return r
	}
	r.State = "failed"
	r.Error = RedactDownload(err.Error(), "", "")
	recovery := p.Recovery()
	r.Recovery = &recovery
	return r
}

func (p ServicePlan) installationResult(err error) ServiceResult {
	if err == nil && (p.Role == "worker" || p.Role == "auto") {
		receipt, e := serviceReceipt(p.Directory)
		if e != nil {
			return p.Result(e)
		}
		if receipt.State == "completed" {
			return ServiceResult{State: "verifying", Tag: receipt.Tag}
		}
	}
	return p.Result(err)
}

// CLI and automatic installation publish the same authoritative outcome. Read-only
// checks and database-only maintenance do not erase an unresolved update failure.
func reportCLI(o options, out io.Writer, update func(io.Writer) error) error {
	if o.check || o.databaseOnly || o.role == "share-node" {
		writer := downloadOutput{out: out, proxy: o.proxy}
		return writer.finish(update(&writer))
	}
	command, err := os.Executable()
	if err != nil {
		return err
	}
	p := ServicePlan{Command: command, Directory: o.directory, Executable: filepath.Join(o.binDir, "project-alpha"), Role: o.role, Repo: o.repo, Tag: o.tag, Prerelease: o.prerelease, ServicesOnly: o.servicesOnly}
	log, err := os.OpenFile(filepath.Join(o.directory, "update.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		defer log.Close()
		writer := downloadOutput{out: io.MultiWriter(out, log), proxy: o.proxy}
		err = writer.finish(update(&writer))
	}
	result := p.installationResult(err)
	if err != nil && log != nil {
		fmt.Fprintln(log, result.Error)
	}
	if e := WriteJSON(filepath.Join(o.directory, "update-result.json"), result); e != nil {
		return errors.Join(err, fmt.Errorf("保存更新结果失败：%w", e))
	}
	return err
}

// RedactDownload is shared by the preparing updater and its parent, which
// also receives stderr when the updater fails before writing its own log.
func RedactDownload(text, proxy, token string) string {
	for _, addr := range []string{proxy, os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy"), os.Getenv("HTTP_PROXY"), os.Getenv("http_proxy")} {
		if addr == "" {
			continue
		}
		u, err := url.Parse(addr)
		if err != nil || u.User == nil {
			if err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") || strings.Contains(addr, "@") {
				text = strings.ReplaceAll(text, addr, "[redacted]")
			}
			continue
		}
		text = strings.ReplaceAll(text, addr, "[redacted]")
		password, _ := u.User.Password()
		_, encoded, _ := strings.Cut(u.User.String(), ":")
		for _, value := range []string{u.Redacted(), u.User.String(), u.User.Username() + ":" + password, encoded, password} {
			if value != "" {
				text = strings.ReplaceAll(text, value, "[redacted]")
			}
		}
	}
	for _, value := range []string{token, os.Getenv("GH_TOKEN"), os.Getenv("GITHUB_TOKEN")} {
		if value != "" {
			text = strings.ReplaceAll(text, value, "[redacted]")
		}
	}
	return text
}

// Subprocess output may split credentials across several writes.
type downloadOutput struct {
	out     io.Writer
	proxy   string
	pending []byte
}

func (w *downloadOutput) Write(p []byte) (int, error) {
	w.pending = append(w.pending, p...)
	if n := bytes.LastIndexByte(w.pending, '\n'); n >= 0 {
		if err := w.flush(n + 1); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *downloadOutput) flush(n int) error {
	text := RedactDownload(string(w.pending[:n]), w.proxy, "")
	w.pending = w.pending[n:]
	_, err := io.WriteString(w.out, text)
	return err
}

func (w *downloadOutput) finish(err error) error {
	if len(w.pending) > 0 {
		if e := w.flush(len(w.pending)); e != nil {
			err = errors.Join(err, e)
		}
	}
	if err != nil {
		if message := RedactDownload(err.Error(), w.proxy, ""); message != err.Error() {
			return errors.New(message)
		}
	}
	return err
}
