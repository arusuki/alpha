package bastion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"time"
)

type savedFile struct {
	path   string
	raw    []byte
	mode   os.FileMode
	exists bool
}

type shareInstall struct {
	installation
	unit                       string
	existing                   bool
	createdUsers               []shareAccount
	createdHomes               []string
	createdInstall             bool
	createdKeys                bool
	keyLock                    *os.File
	saved                      []savedFile
	sshChanged, serviceChanged bool
}

func managedProxyUnit() (bool, error) {
	raw, _, err := rootFile(proxyUnitPath)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(raw, proxyUnit()) {
		return false, fmt.Errorf("代理服务单元已改变，拒绝覆盖或卸载")
	}
	return true, nil
}

func (s *shareInstall) inspect() error {
	if _, err := os.Lstat(installationDirectory); err == nil {
		r, old, e := systemKeyStore().open()
		if e != nil {
			return fmt.Errorf("已有安装格式无效，原数据保留，请使用新的安装环境；--uninstall 仅支持具有完整 alpha-jump/alpha-worker 身份记录的安装: %w", e)
		}
		r.Close()
		s.ControlKeys = mergeControlKeys(old.ControlKeys, s.ControlKeys)
		s.existing = true
		s.JumpUID, s.JumpGID, s.WorkerUID, s.WorkerGID = old.JumpUID, old.JumpGID, old.WorkerUID, old.WorkerGID
	} else if !os.IsNotExist(err) {
		return err
	}
	if !s.existing {
		for _, a := range s.accounts() {
			if _, err := user.Lookup(a.name); err == nil {
				return fmt.Errorf("%s 已存在，拒绝覆盖未管理账号", a.name)
			} else if _, ok := err.(user.UnknownUserError); !ok {
				return err
			}
			if _, err := user.LookupGroup(a.name); err == nil {
				return fmt.Errorf("%s 组已存在，拒绝覆盖", a.name)
			} else if _, ok := err.(user.UnknownGroupError); !ok {
				return err
			}
			if err := a.checkHome(); err != nil {
				return err
			}
		}
	}
	hasUnit, err := managedProxyUnit()
	if err != nil {
		return err
	}
	if hasUnit && !s.existing {
		return fmt.Errorf("代理服务单元已存在且不属于当前安装，拒绝覆盖")
	}
	return nil
}

func (s *shareInstall) createAccounts(ctx context.Context) error {
	for _, a := range s.accounts() {
		_, err := os.Lstat(a.home)
		missing := os.IsNotExist(err)
		if err != nil && !missing {
			return err
		}
		if err = rootDirectory(a.home, 0o755); err != nil {
			return err
		}
		if missing {
			s.createdHomes = append(s.createdHomes, a.home)
		}
		shell := "/bin/false"
		if a.name == WorkerUser {
			shell = "/bin/sh"
		}
		args := []string{"--system", "--user-group", "--home-dir", a.home, "--no-create-home", "--shell", shell, "--password", "*"}
		if a.name == WorkerUser {
			args = append(args, "--groups", JumpUser)
		}
		if _, err = installRun(ctx, "/usr/sbin/useradd", append(args, a.name)...); err != nil {
			return err
		}
		created, err := lookupShareAccount(a.name)
		if err != nil {
			return fmt.Errorf("%s 已创建但身份读取失败，保留账号请人工核对: %w", a.name, err)
		}
		if created.home != a.home || created.uid <= 0 || created.gid <= 0 {
			return fmt.Errorf("%s 创建后身份不匹配，保留账号请人工核对", a.name)
		}
		s.createdUsers = append(s.createdUsers, created)
		if a.name == JumpUser {
			s.JumpUID, s.JumpGID = created.uid, created.gid
		} else {
			s.WorkerUID, s.WorkerGID = created.uid, created.gid
		}
	}
	return nil
}

func (s *shareInstall) prepareKeys() error {
	if err := rootDirectory(installationDirectory, 0o755); err != nil {
		return err
	}
	s.createdInstall = !s.existing
	keys := filepath.Join(installationDirectory, "keys")
	if err := os.Mkdir(keys, 0o700); err == nil {
		s.createdKeys = true
		if err = os.Chown(keys, s.WorkerUID, s.JumpGID); err != nil {
			return err
		}
		if err = os.Chmod(keys, os.ModeSetgid|0o750); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}
	r, err := os.OpenRoot(installationDirectory)
	if err != nil {
		return err
	}
	defer r.Close()
	k, err := openKeys(r, s.installation)
	if err != nil {
		return err
	}
	defer k.Close()
	s.keyLock, err = lockKeyFiles(k, s.installation)
	if err != nil {
		return err
	}
	_, err = loadSnapshot(k, s.installation)
	return err
}

func (s *shareInstall) write(path string, raw []byte, mode os.FileMode) error {
	previous, perm, err := rootFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if e := atomicRootFile(path, raw, mode); e != nil {
		return e
	}
	s.saved = append(s.saved, savedFile{path, previous, perm, err == nil})
	return nil
}

func (s *shareInstall) installFiles(ctx context.Context) error {
	source, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err = rootDirectory(filepath.Dir(readerExecutable), 0o755); err != nil {
		return err
	}
	original, mode, err := rootFile(sshConfigPath)
	if err != nil {
		return err
	}
	candidate, err := configuredSSH(original)
	if err != nil {
		return err
	}
	if err = s.write(readerExecutable, binary, 0o755); err != nil {
		return err
	}
	if err = validateSSH(ctx, candidate, true); err != nil {
		return err
	}
	manifest, err := marshalInstallation(s.installation)
	if err != nil {
		return err
	}
	if err = s.write(filepath.Join(installationDirectory, "installation.json"), manifest, 0o644); err != nil {
		return err
	}
	if err = s.write(workerKeysPath, controlAuthorizedKeys(s.ControlKeys), 0o644); err != nil {
		return err
	}
	if err = s.write(proxyUnitPath, proxyUnit(), 0o644); err != nil {
		return err
	}
	backup := sshConfigPath + ".before-alpha-share-node"
	if _, err = os.Lstat(backup); os.IsNotExist(err) {
		if err = atomicRootFile(backup, original, 0o600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err = s.write(sshConfigPath, candidate, mode); err != nil {
		return err
	}
	s.sshChanged = true
	if err = reloadSSH(ctx, s.unit); err != nil {
		return fmt.Errorf("重载失败，撤销本次安装: %w", err)
	}
	return nil
}

func (s *shareInstall) enableProxy(ctx context.Context) error {
	s.serviceChanged = true
	for _, args := range [][]string{{"daemon-reload"}, {"enable", proxyUnitName}, {"restart", proxyUnitName}} {
		if _, err := installRun(ctx, "systemctl", args...); err != nil {
			return err
		}
	}
	return nil
}

// Only roll back successful writes and paths created by this attempt.
func (s *shareInstall) rollback(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	var failures []error
	record := func(err error) {
		if err != nil {
			failures = append(failures, err)
		}
	}
	run := func(name string, args ...string) {
		_, err := installRun(ctx, name, args...)
		record(err)
	}
	if s.serviceChanged && !s.existing {
		run("systemctl", "disable", "--now", proxyUnitName)
	}
	for i := len(s.saved) - 1; i >= 0; i-- {
		v := s.saved[i]
		if v.exists {
			record(atomicRootFile(v.path, v.raw, v.mode))
		} else {
			record(removeIfPresent(v.path))
		}
	}
	if s.sshChanged {
		record(reloadSSH(ctx, s.unit))
	}
	if s.serviceChanged {
		run("systemctl", "daemon-reload")
		if s.existing {
			run("systemctl", "restart", proxyUnitName)
		}
	}
	for i := len(s.createdUsers) - 1; i >= 0; i-- {
		record(s.createdUsers[i].remove(ctx))
	}
	if s.createdKeys {
		dir := filepath.Join(installationDirectory, "keys")
		if s.keyLock != nil {
			record(removeCreatedLock(dir, s.keyLock))
		}
		record(removeIfPresent(dir))
	}
	if s.createdInstall {
		record(removeIfPresent(installationDirectory))
	}
	for _, home := range s.createdHomes {
		if _, err := user.Lookup(filepath.Base(home)); err != nil {
			if _, absent := err.(user.UnknownUserError); absent {
				record(removeIfPresent(home))
			} else {
				record(err)
			}
		}
	}
	return errors.Join(failures...)
}

func removeCreatedLock(dir string, lock *os.File) error {
	held, err := lock.Stat()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, ".lock")
	current, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(held, current) {
		return fmt.Errorf("公钥锁已替换，保留 %s", path)
	}
	return os.Remove(path)
}

func initializeShare(ctx context.Context, c installation, noReload, noService bool, out io.Writer) (result error) {
	unit, err := sshUnit(ctx, noReload)
	if err != nil {
		return err
	}
	s := shareInstall{installation: c, unit: unit}
	if err = s.inspect(); err != nil {
		return err
	}
	defer func() {
		if result != nil {
			if err := s.rollback(ctx); err != nil {
				result = errors.Join(result, fmt.Errorf("回滚安装失败: %w", err))
			}
		}
		if s.keyLock != nil {
			s.keyLock.Close()
		}
	}()
	if !s.existing {
		if err = s.createAccounts(ctx); err != nil {
			return err
		}
	}
	if err = s.prepareKeys(); err != nil {
		return err
	}
	if err = s.installFiles(ctx); err != nil {
		return err
	}
	if !noService {
		if err = s.enableProxy(ctx); err != nil {
			return err
		}
	}
	if len(s.ControlKeys) == 0 {
		fmt.Fprintln(out, "尚未添加管理公钥；请用 --add-control-key 或 --add-control-file 授权总控后再加入分享池。")
	}
	_, err = fmt.Fprintf(out, "share node 已初始化：alpha-worker 负责内部命令及 HTTP 代理，alpha-jump 负责成员访问；总控网页入口 %s -> %s。\n", netAddress(s.ListenHost, s.StatusPort), s.ControlURL)
	return err
}
