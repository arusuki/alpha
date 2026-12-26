package bastion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
	"time"
)

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (a shareAccount) checkHome() error {
	info, err := os.Lstat(a.home)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s home 身份或权限无效，拒绝操作", a.name)
	}
	entries, err := os.ReadDir(a.home)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s home 包含额外文件，保留数据并拒绝操作", a.name)
	}
	return nil
}

func (a shareAccount) groupExists() (bool, error) {
	g, err := user.LookupGroup(a.name)
	if _, ok := err.(user.UnknownGroupError); ok {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if g.Gid != strconv.Itoa(a.gid) {
		return false, fmt.Errorf("%s 组身份已改变，拒绝删除", a.name)
	}
	return true, nil
}

func (a shareAccount) userExists() (bool, error) {
	current, err := lookupShareAccount(a.name)
	if _, ok := err.(user.UnknownUserError); ok {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current != a {
		return false, fmt.Errorf("%s 身份已改变，拒绝卸载", a.name)
	}
	return true, nil
}

func (a shareAccount) checkIdle(ctx context.Context) error {
	if err := a.checkHome(); err != nil {
		return err
	}
	if _, err := a.groupExists(); err != nil {
		return err
	}
	if present, err := a.userExists(); err != nil || !present {
		return err
	}
	err := exec.CommandContext(ctx, "pgrep", "-u", strconv.Itoa(a.uid)).Run()
	if err == nil {
		return fmt.Errorf("%s 仍有进程，请先断开管理及成员 SSH 连接后卸载", a.name)
	}
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
		return fmt.Errorf("无法检查 %s 的进程: %w", a.name, err)
	}
	return nil
}

func (a shareAccount) remove(ctx context.Context) error {
	if exists, err := a.userExists(); err != nil {
		return err
	} else if exists {
		if _, err = installRun(ctx, "/usr/sbin/userdel", a.name); err != nil {
			return err
		}
	}
	exists, err := a.groupExists()
	if err != nil || !exists {
		return err
	}
	_, err = installRun(ctx, "/usr/sbin/groupdel", a.name)
	return err
}

func absentShare(out io.Writer) error {
	for _, name := range []string{JumpUser, WorkerUser} {
		if _, err := user.Lookup(name); err == nil {
			return fmt.Errorf("缺失安装记录但 %s 仍存在，拒绝删除未核对账号", name)
		} else if _, ok := err.(user.UnknownUserError); !ok {
			return err
		}
	}
	_, err := fmt.Fprintln(out, "share node 未安装。")
	return err
}

func checkShareFiles(r *os.Root) error {
	entries, err := rootEntries(r)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "installation.json", "worker_authorized_keys", "keys":
		default:
			return fmt.Errorf("安装目录包含未知文件 %s，拒绝清理", entry.Name())
		}
	}
	for _, path := range []string{readerExecutable, workerKeysPath} {
		if _, _, err = rootFile(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func removeShareSSH(ctx context.Context, noReload bool) error {
	unit, err := sshUnit(ctx, noReload)
	if err != nil {
		return err
	}
	original, mode, err := rootFile(sshConfigPath)
	if err != nil {
		return err
	}
	candidate, err := removeManagedSSH(original)
	if err != nil {
		return err
	}
	if err = validateSSH(ctx, candidate, false); err != nil {
		return err
	}
	if err = atomicRootFile(sshConfigPath, candidate, mode); err != nil {
		return err
	}
	if err = reloadSSH(ctx, unit); err != nil {
		restore := atomicRootFile(sshConfigPath, original, mode)
		if restore == nil {
			retry, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			restore = reloadSSH(retry, unit)
		}
		if restore != nil {
			return errors.Join(fmt.Errorf("卸载重载失败: %w", err), fmt.Errorf("恢复原 SSH 配置失败: %w", restore))
		}
		return fmt.Errorf("卸载重载失败，SSH 配置已恢复: %w", err)
	}
	return nil
}

func removeShareFiles(ctx context.Context, r, k *os.Root, keyEntries []os.DirEntry, noService bool) error {
	for _, entry := range keyEntries {
		if err := k.Remove(entry.Name()); err != nil {
			return err
		}
	}
	for _, name := range []string{"keys", "worker_authorized_keys"} {
		if err := r.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, path := range []string{readerExecutable, proxyUnitPath} {
		if err := removeIfPresent(path); err != nil {
			return err
		}
	}
	if !noService {
		if _, err := installRun(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	for _, home := range []string{workerHome, jumpHome} {
		if err := removeIfPresent(home); err != nil {
			return fmt.Errorf("账号和 SSH 配置已撤销；home 非空或无法删除，保留 %s: %w", home, err)
		}
	}
	// Keep the manifest until the last step so retries can verify identities.
	if err := r.Remove("installation.json"); err != nil {
		return err
	}
	return os.Remove(installationDirectory)
}

func restartShareProxy(ctx context.Context, worker shareAccount) error {
	if exists, err := worker.userExists(); err != nil || !exists {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_, err := installRun(ctx, "systemctl", "start", proxyUnitName)
	return err
}

func uninstallShare(ctx context.Context, noReload, noService bool, out io.Writer) (result error) {
	if _, err := os.Lstat(installationDirectory); os.IsNotExist(err) {
		return absentShare(out)
	} else if err != nil {
		return err
	}
	r, c, err := systemKeyStore().openUninstallManifest()
	if err != nil {
		return err
	}
	defer r.Close()
	if err = checkShareFiles(r); err != nil {
		return err
	}
	hasUnit, err := managedProxyUnit()
	if err != nil {
		return err
	}
	accounts := c.accounts()
	if !noService && hasUnit {
		_, activeErr := installRun(ctx, "systemctl", "is-active", "--quiet", proxyUnitName)
		if _, err = installRun(ctx, "systemctl", "stop", proxyUnitName); err != nil {
			return err
		}
		if activeErr == nil {
			defer func() {
				if result != nil {
					result = errors.Join(result, restartShareProxy(ctx, accounts[1]))
				}
			}()
		}
	}
	for _, a := range accounts {
		if err = a.checkIdle(ctx); err != nil {
			return err
		}
	}
	k, err := openKeys(r, c)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var entries []os.DirEntry
	if k != nil {
		defer k.Close()
		entries, err = uninstallKeyEntries(k, c)
		if err != nil {
			return err
		}
	}
	if err = removeShareSSH(ctx, noReload); err != nil {
		return err
	}
	if !noService && hasUnit {
		if _, err = installRun(ctx, "systemctl", "disable", proxyUnitName); err != nil {
			return err
		}
	}
	// The worker depends on the jump group.
	for i := len(accounts) - 1; i >= 0; i-- {
		if err = accounts[i].remove(ctx); err != nil {
			return err
		}
	}
	if err = removeShareFiles(ctx, r, k, entries, noService); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "已撤销 share node HTTP 代理服务及 SSH 配置，删除 alpha-worker、alpha-jump、工具和公钥数据；sshd 原始备份保留。")
	return err
}

// Removal needs recorded identities, not a runnable installation. Never migrate
// or rewrite the manifest, and never infer missing IDs from existing accounts.
func (s keyStore) openUninstallManifest() (*os.Root, installation, error) {
	var c installation
	r, raw, err := s.readManifest()
	if err != nil {
		return nil, c, err
	}
	var fields map[string]json.RawMessage
	err = strictJSON(raw, &fields)
	if err == nil {
		for _, field := range []struct {
			name string
			id   *int
		}{{"jump_uid", &c.JumpUID}, {"jump_gid", &c.JumpGID}, {"worker_uid", &c.WorkerUID}, {"worker_gid", &c.WorkerGID}} {
			if e := json.Unmarshal(fields[field.name], field.id); e != nil || *field.id <= 0 {
				err = fmt.Errorf("%s 必须为正整数", field.name)
				break
			}
		}
	}
	if err == nil && c.WorkerUID == c.JumpUID {
		err = fmt.Errorf("两个专用账号的 UID 不能相同")
	}
	if err != nil {
		r.Close()
		return nil, c, fmt.Errorf("安装记录缺少有效的双账号身份，保留数据并拒绝卸载；需人工核对并备份清理原安装，不能用服务用户替代专用账号: %w", err)
	}
	return r, c, nil
}

// Explicit uninstall removes managed key files without interpreting their data.
func uninstallKeyEntries(k *os.Root, c installation) ([]os.DirEntry, error) {
	entries, err := rootEntries(k)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Name() != "keys.json" && entry.Name() != ".lock" {
			return nil, fmt.Errorf("公钥目录包含未知文件 %s，拒绝清理", entry.Name())
		}
		info, err := k.Lstat(entry.Name())
		if err != nil {
			return nil, err
		}
		if !validPrivateFile(info, c.WorkerUID, c.JumpGID, 0o037) {
			return nil, fmt.Errorf("公钥文件身份或权限无效，拒绝清理")
		}
	}
	return entries, nil
}

func rootEntries(r *os.Root) ([]os.DirEntry, error) {
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}
