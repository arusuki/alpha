package linkhost

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"

	"project-alpha/internal/platform"

	link "project-alpha/internal/interconnect"
)

const (
	sudoers   = "/etc/sudoers.d/project-alpha-interconnect"
	dropin    = "/etc/systemd/system/docker.service.d/project-alpha-interconnect.conf"
	bootGuard = "[Service]\nExecStartPre=" + link.Helper + " guard\n"
)

func sudoRule(account string) string {
	return "# project-alpha interconnect\n" + account + " ALL=(root) NOPASSWD: " + link.Helper + " \"\"\n"
}

func secureDir(path string) error {
	if path != "/" {
		if err := secureDir(filepath.Dir(path)); err != nil {
			return err
		}
	}
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if err = os.Mkdir(path, 0o755); err != nil {
			return err
		}
		st, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.IsDir() || sys.Uid != 0 || st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("目录必须由 root 拥有且普通用户不可写: %s", path)
	}
	return nil
}

func Init(ctx context.Context, args []string, out io.Writer, checkRemoval func(*sql.DB) error) error {
	if len(args) == 0 || args[0] == "--help" {
		fmt.Fprintln(out, "project-alpha interconnect init [--user USER] [--data-dir DIR] [--uninstall]")
		return nil
	}
	if args[0] != "init" {
		return fmt.Errorf("需要 interconnect init")
	}
	fs := flag.NewFlagSet("interconnect init", flag.ContinueOnError)
	fs.SetOutput(out)
	account := fs.String("user", "project-alpha", "运行 worker 的普通用户")
	dir := fs.String("data-dir", "/var/lib/project-alpha-worker", "已初始化的 worker 数据目录")
	remove := fs.Bool("uninstall", false, "撤销已完成互联清理的节点安装")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("多余的参数")
	}
	if *remove && checkRemoval == nil {
		return fmt.Errorf("缺少 worker 互联卸载检查")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return fmt.Errorf("请管理员在 Linux worker 上运行此初始化命令")
	}
	if *remove {
		return uninstall(ctx, checkRemoval)
	}
	return initialize(ctx, *account, *dir)
}

type installer struct{ exec hostExec }

func initialize(ctx context.Context, account, dir string) error {
	if !regexp.MustCompile("^[a-z_][a-z0-9_-]{0,31}$").MatchString(account) {
		return fmt.Errorf("服务用户名无效")
	}
	u, err := user.Lookup(account)
	if err != nil || u.Uid == "0" {
		return fmt.Errorf("需要已存在的普通服务用户")
	}
	directory, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	db, err := platform.OpenExistingDatabase(directory, true)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	id, err := db.CheckMode("worker")
	if err != nil {
		return err
	}
	path, err := configuredSocket(db)
	if err != nil {
		return err
	}
	h := installer{exec: hostExec{install: installation{Worker: id, Directory: directory, User: account, Socket: path}}}
	if h.exec.install.Daemon, err = h.exec.info(ctx); err != nil {
		return err
	}
	return h.installHelper(ctx)
}

func (h *installer) installHelper(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	src := filepath.Join(filepath.Dir(self), "alpha-interconnect-helper")
	helper, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("读取同一发布包中的 helper: %w", err)
	}
	for _, d := range []string{stateDir, filepath.Dir(link.Helper), filepath.Dir(sudoers), filepath.Dir(dropin)} {
		if err = secureDir(d); err != nil {
			return err
		}
	}
	lock, err := lockState()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = h.prepareInstall(ctx, helper); err != nil {
		return err
	}
	install := h.exec.install
	if err = writeInstall(install); err != nil {
		return err
	}
	if err = atomicFile(link.Helper, helper, 0o755); err != nil {
		return err
	}
	if err = atomicFile(dropin, []byte(bootGuard), 0o644); err != nil {
		return err
	}
	if _, err = h.exec.run(ctx, nil, "", "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err = atomicFile(sudoers, []byte(sudoRule(install.User)), 0o440); err != nil {
		return err
	}
	install.PreviousDigest = ""
	return writeInstall(install)
}

func (v installation) sameWorker(old installation) bool {
	return v.Worker == old.Worker && v.Daemon == old.Daemon && v.User == old.User && v.Directory == old.Directory && v.Socket == old.Socket
}

func (v installation) ownsHelper(digest string) bool {
	return digest != "" && (digest == v.Digest || digest == v.PreviousDigest)
}

func (h *installer) prepareInstall(ctx context.Context, helper []byte) error {
	var old installation
	err := read(stateDir+"/install.json", &old)
	fresh := os.IsNotExist(err)
	if !fresh && (err != nil || !h.exec.install.sameWorker(old)) {
		return fmt.Errorf("已有安装记录不匹配，请先完成原节点清理")
	}
	rule := sudoRule(h.exec.install.User)
	for path, expected := range map[string]string{sudoers: rule, dropin: bootGuard, link.Helper: ""} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if path == link.Helper {
			h.exec.install.PreviousDigest = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		if err != nil || fresh || expected != "" && string(data) != expected || path == link.Helper && !old.ownsHelper(h.exec.install.PreviousDigest) {
			return fmt.Errorf("安装路径已有其他内容: %s", path)
		}
	}
	if _, err = h.exec.run(ctx, nil, rule, "visudo", "-c", "-f", "-"); err != nil {
		return err
	}
	h.exec.install.Digest = fmt.Sprintf("%x", sha256.Sum256(helper))
	return h.prepareLedger(old, fresh)
}

func (h *installer) prepareLedger(old installation, fresh bool) error {
	var current ledger
	err := read(stateDir+"/ledger.json", &current)
	if fresh {
		if os.IsNotExist(err) {
			current.Format = ledgerFormat
			return current.save()
		}
		if err != nil || !reflect.DeepEqual(current, ledger{Format: ledgerFormat}) {
			return fmt.Errorf("已有互联归属记录，请核实原安装，保留已有配置")
		}
		return nil
	}
	if err != nil || current.Format != ledgerFormat {
		return fmt.Errorf("原互联归属记录缺失或格式不符，保留已有配置")
	}
	if old.Digest == h.exec.install.Digest && h.exec.install.PreviousDigest == h.exec.install.Digest {
		return nil
	}
	// Invalidate the old policy before replacing the record or binary. Checking
	// the actual helper digest also covers a retry after an interrupted install.
	current.FirewallHash = ""
	return current.save()
}

func writeInstall(v installation) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return atomicFile(stateDir+"/install.json", b, 0o600)
}

func uninstall(ctx context.Context, checkRemoval func(*sql.DB) error) error {
	h, lock, err := load()
	if err != nil {
		return err
	}
	defer lock.Close()
	if len(h.state.Endpoints) != 0 || len(h.state.Routes) != 0 {
		return fmt.Errorf("请在总控退出所有端点并等待清理确认后卸载")
	}
	db, err := platform.OpenExistingDatabase(h.exec.install.Directory, true)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	if err = checkRemoval(db.SQL); err != nil {
		return err
	}
	for path, expected := range map[string]string{sudoers: sudoRule(h.exec.install.User), dropin: bootGuard} {
		b, e := os.ReadFile(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil || string(b) != expected {
			return fmt.Errorf("安装文件归属不符: %s", path)
		}
	}
	binary, e := os.ReadFile(link.Helper)
	if e != nil && !os.IsNotExist(e) {
		return e
	}
	if e == nil {
		actual := fmt.Sprintf("%x", sha256.Sum256(binary))
		if !h.exec.install.ownsHelper(actual) {
			return fmt.Errorf("已安装的 helper 内容改变，请核实归属")
		}
	}
	for _, ch := range chains {
		if err = h.fw.chain(ctx, ch, nil, true); err != nil {
			return err
		}
	}
	for _, path := range []string{sudoers, dropin, link.Helper} {
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if _, err = h.exec.run(ctx, nil, "", "systemctl", "daemon-reload"); err != nil {
		return err
	}
	for _, name := range strings.Fields("install.json ledger.json lock") {
		if err = os.Remove(filepath.Join(stateDir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Remove(stateDir)
}
