package bastion

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"project-alpha/internal/platform"
)

const (
	sshConfigPath  = "/etc/ssh/sshd_config"
	jumpHome       = "/var/empty/alpha-jump"
	workerHome     = "/var/empty/alpha-worker"
	workerKeysPath = installationDirectory + "/worker_authorized_keys"
	configBegin    = "# BEGIN project-alpha share-node"
	configEnd      = "# END project-alpha share-node"
)

func accountSSHConfig(name string) string {
	common := `    AuthenticationMethods publickey
    PubkeyAuthentication yes
    TrustedUserCAKeys none
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    AllowStreamLocalForwarding no
    AllowAgentForwarding no
    X11Forwarding no
    PermitTTY no
    PermitUserRC no
    PermitTunnel no
`
	if name == JumpUser {
		return "Match User alpha-jump\n" + common + `    AuthorizedKeysFile none
    AuthorizedKeysCommand /usr/local/libexec/project-alpha-jump bastion authorized-keys %u %U
    AuthorizedKeysCommandUser alpha-jump
    DisableForwarding no
    AllowTcpForwarding local
    PermitOpen any
    GatewayPorts no
    PermitListen none
    MaxSessions 0
    ForceCommand /bin/false
`
	}
	return "Match User alpha-worker\n" + common + fmt.Sprintf(`    AuthorizedKeysFile %s
    AuthorizedKeysCommand none
    DisableForwarding yes
    AllowTcpForwarding no
    GatewayPorts no
    PermitOpen none
    PermitListen none
    MaxSessions 4
    ForceCommand %s bastion command
`, workerKeysPath, readerExecutable)
}

func jumpSSHConfig() string {
	return configBegin + "\n" + accountSSHConfig(JumpUser) + accountSSHConfig(WorkerUser) + "Match all\n" + configEnd + "\n"
}

func removeManagedSSH(raw []byte) ([]byte, error) {
	s := string(raw)
	begin, end := strings.Index(s, configBegin), strings.Index(s, configEnd)
	if begin < 0 && end < 0 {
		return raw, nil
	}
	if begin < 0 || end < begin || strings.Count(s, configBegin) != 1 || strings.Count(s, configEnd) != 1 || strings.TrimSpace(s[end+len(configEnd):]) != "" {
		return nil, fmt.Errorf("sshd_config 的分享节点配置标记无效或未处于末尾")
	}
	return []byte(strings.TrimSuffix(s[:begin], "\n")), nil
}

func configuredSSH(raw []byte) ([]byte, error) {
	original, err := removeManagedSSH(raw)
	if err != nil {
		return nil, err
	}
	return []byte(string(original) + "\n" + jumpSSHConfig()), nil
}

func checkEffectiveSSH(raw []byte, name string) error {
	effective := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.SplitN(line, " ", 2)
		if len(parts) == 2 {
			effective[parts[0]] = parts[1]
		}
	}
	for _, line := range strings.Split(accountSSHConfig(name), "\n") {
		parts := strings.Fields(line)
		if len(parts) < 2 || parts[0] == "Match" {
			continue
		}
		if effective[strings.ToLower(parts[0])] != strings.Join(parts[1:], " ") {
			return fmt.Errorf("sshd 已有配置与 %s 的 %s 冲突", name, parts[0])
		}
	}
	return nil
}

func installRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func rootDirectory(path string, mode os.FileMode) error {
	parent := filepath.Dir(path)
	if parent != path {
		info, err := os.Lstat(parent)
		if os.IsNotExist(err) {
			if err = rootDirectory(parent, 0o755); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else {
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || int(st.Uid) != 0 || info.Mode().Perm()&0o022 != 0 {
				return fmt.Errorf("安装路径上级属主或权限无效: %s", parent)
			}
		}
	}
	if err := os.Mkdir(path, mode); err != nil && !os.IsExist(err) {
		return err
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || canonical != path {
		return fmt.Errorf("安装路径不能经过符号链接: %s", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(st.Uid) != 0 || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("安装路径属主或权限无效: %s", path)
	}
	return os.Chmod(path, mode)
}

func rootFile(path string) ([]byte, os.FileMode, error) {
	r, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, 0, err
	}
	defer r.Close()
	raw, err := readPrivateFile(r, filepath.Base(path), 0, -1, 0o022, 256<<20)
	if err != nil {
		return nil, 0, err
	}
	info, err := r.Stat(filepath.Base(path))
	if err != nil {
		return nil, 0, err
	}
	return raw, info.Mode().Perm(), nil
}

func atomicRootFile(path string, raw []byte, mode os.FileMode) error {
	if _, _, err := rootFile(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".alpha-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func validateSSH(ctx context.Context, raw []byte, checkAccounts bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(sshConfigPath), ".alpha-sshd-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if _, err = installRun(ctx, "/usr/sbin/sshd", "-t", "-f", tmp.Name()); err != nil {
		return err
	}
	if checkAccounts {
		for _, name := range []string{JumpUser, WorkerUser} {
			out, err := installRun(ctx, "/usr/sbin/sshd", "-T", "-f", tmp.Name(), "-C", "user="+name+",host=localhost,addr=127.0.0.1")
			if err != nil {
				return err
			}
			if err = checkEffectiveSSH(out, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func sshUnit(ctx context.Context, noReload bool) (string, error) {
	if noReload {
		return "", nil
	}
	for _, name := range []string{"ssh.service", "sshd.service"} {
		if _, err := installRun(ctx, "systemctl", "is-active", "--quiet", name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("没有活动的 ssh/sshd 服务；自行管理 sshd 时使用 --no-reload")
}

func reloadSSH(ctx context.Context, unit string) error {
	if unit == "" {
		return nil
	}
	_, err := installRun(ctx, "systemctl", "reload", unit)
	return err
}

// CLI is used only by sshd's root-owned command/reader executable.
func CLI(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(out, `用法：
  project-alpha bastion <子命令>

内部子命令（由 sshd 调用）：
  authorized-keys <账号名> <UID>  读取成员授权公钥
  command                       执行 alpha-worker 公钥管理协议

使用 project-alpha bastion <子命令> --help 查看详细用法。
安装和卸载请使用 project-alpha share-node --help。
`)
		return nil
	}
	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		switch args[0] {
		case "authorized-keys":
			fmt.Fprint(out, "用法：\n  project-alpha bastion authorized-keys <账号名> <UID>\n\n由 sshd 的 AuthorizedKeysCommand 以 alpha-jump 运行，将成员授权公钥写入标准输出。\n")
			return nil
		case "command":
			fmt.Fprint(out, "用法：\n  project-alpha bastion command\n\n由 sshd 以 alpha-worker 运行，从标准输入读取公钥管理 JSON 请求并输出 JSON 响应。\nSSH_ORIGINAL_COMMAND 必须为 alpha-worker cmd。\n")
			return nil
		}
	}
	if len(args) == 3 && args[0] == "authorized-keys" {
		return systemKeyStore().authorizedKeys(args[1], args[2], out)
	}
	if len(args) == 1 && args[0] == "command" {
		return serveCommand(systemKeyStore(), os.Getenv("SSH_ORIGINAL_COMMAND"), os.Stdin, out)
	}
	return fmt.Errorf("请在 share node 使用 project-alpha share-node 初始化；加 --uninstall 撤销安装")
}

type shareOptions struct {
	installation
	serve, uninstall, addOnly bool
	noReload, noService       bool
}

func InitializeCLI(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && (args[0] == "status" || args[0] == "log") {
		return shareServiceCLI(ctx, args[0], args[1:], out)
	}
	o, err := parseShareOptions(args, out)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if o.serve {
		return serveShareProxy(ctx, systemKeyStore())
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("管理分享节点安装及公钥需要 sudo；日常 SSH 管理使用 alpha-worker")
	}
	lock, err := lockShareInstall()
	if err != nil {
		return err
	}
	defer lock.Close()
	switch {
	case o.uninstall:
		return uninstallShare(ctx, o.noReload, o.noService, out)
	case o.addOnly:
		if err = appendControlKeys(systemKeyStore(), o.ControlKeys, atomicRootFile); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "管理公钥已添加（重复公钥自动忽略），无需重启服务。")
		return err
	default:
		return initializeShare(ctx, o.installation, o.noReload, o.noService, out)
	}
}

func onlyShareFlags(p *flag.FlagSet, allowed ...string) error {
	var err error
	p.Visit(func(f *flag.Flag) {
		if !slices.Contains(allowed, f.Name) {
			err = fmt.Errorf("当前操作不接受 --%s", f.Name)
		}
	})
	return err
}

func parseShareOptions(args []string, out io.Writer) (shareOptions, error) {
	var o shareOptions
	o.Version = installationFormat
	p := flag.NewFlagSet("project-alpha share-node", flag.ContinueOnError)
	p.SetOutput(out)
	p.Usage = func() {
		fmt.Fprint(p.Output(), `用法：
  sudo project-alpha share-node --listen-host IP --control-url URL [--control-key-file FILE] [选项]
  sudo project-alpha share-node --add-control-key "ssh-ed25519 AAAA…"
  sudo project-alpha share-node --add-control-file FILE
  sudo project-alpha share-node --uninstall [--no-reload] [--no-service]
  project-alpha share-node status
  project-alpha share-node log [-n 行数] [-f]

在分享节点上初始化账号、sshd 和 HTTP 代理。systemd 以 alpha-worker 运行代理。
先授权总控公钥，再加入分享池。总控登录 alpha-worker 管理公钥，成员通过 alpha-jump 转发 SSH。
status 查看代理状态。log 默认显示最近 50 行，读取 journal 权限不足时用 sudo。

示例：
  sudo project-alpha share-node --control-key-file /tmp/control-service.pub \
    --listen-host 100.64.0.2 --control-url http://10.0.0.1:8765 --status-port 9765
  sudo project-alpha share-node --uninstall

不用 systemd 时，加 --no-service --no-reload，自行重载 sshd，
再以 alpha-worker 运行 project-alpha share-node --serve。

选项：
`)
		p.PrintDefaults()
	}
	keyPath := p.String("control-key-file", "", "初始化用的总控 SSH 公钥文件，限一行")
	var additions controlKeyFlags
	p.Func("add-control-key", "追加一行总控 SSH 公钥，可重复使用", additions.addKey)
	p.Func("add-control-file", "从文件读取并追加一行总控 SSH 公钥，可重复使用", additions.addFile)
	p.StringVar(&o.ListenHost, "listen-host", "", "分享节点的 Tailscale IP")
	p.IntVar(&o.StatusPort, "status-port", 8765, "成员状态页入口端口")
	p.BoolVar(&o.noReload, "no-reload", false, "校验配置后由管理员重载 sshd")
	p.BoolVar(&o.noService, "no-service", false, "安装代理服务单元，但不调用 systemd 启停；由管理员运行代理")
	p.StringVar(&o.ControlURL, "control-url", "", "分享节点可访问的总控内网 HTTP 或 HTTPS 地址")
	p.BoolVar(&o.serve, "serve", false, "以 alpha-worker 运行已安装的 HTTP 代理")
	p.BoolVar(&o.uninstall, "uninstall", false, "先断开成员和管理 SSH 连接。卸载会停止代理、撤销 SSH 配置并删除专用账号、工具和公钥数据")
	if err := p.Parse(args); err != nil {
		return o, err
	}
	if p.NArg() != 0 {
		return o, fmt.Errorf("不接受额外参数")
	}
	if o.serve {
		return o, onlyShareFlags(p, "serve")
	}
	if o.uninstall {
		return o, onlyShareFlags(p, "uninstall", "no-reload", "no-service")
	}
	if *keyPath != "" {
		if err := additions.addFile(*keyPath); err != nil {
			return o, err
		}
	}
	o.ControlKeys = mergeControlKeys(nil, additions.keys)
	o.addOnly = len(o.ControlKeys) > 0 && *keyPath == "" && o.ListenHost == "" && o.ControlURL == ""
	if o.addOnly {
		return o, onlyShareFlags(p, "add-control-key", "add-control-file")
	}
	if o.ListenHost == "" || o.ControlURL == "" || o.StatusPort < 1024 || o.StatusPort > 65535 {
		return o, fmt.Errorf("初始化需提供 --listen-host、--control-url 和 1024–65535 的 --status-port；管理公钥选填")
	}
	ip, err := platform.InternalIP(o.ListenHost)
	if err != nil {
		return o, err
	}
	o.ListenHost = ip
	target, err := proxyTarget(o.ControlURL)
	if err != nil {
		return o, err
	}
	if target.Host == netAddress(ip, o.StatusPort) {
		return o, fmt.Errorf("总控代理目标不能指向分享节点自身的入口")
	}
	return o, nil
}

func lockShareInstall() (*os.File, error) {
	f, err := os.OpenFile("/run/project-alpha-share-node.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Nlink != 1 || st.Uid != 0 || info.Mode().Perm() != 0o600 {
		f.Close()
		return nil, fmt.Errorf("share node 安装锁无效")
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("share node 正在安装或卸载，请稍后重试")
	}
	return f, nil
}
