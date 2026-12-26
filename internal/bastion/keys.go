package bastion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"syscall"

	"project-alpha/internal/platform"
	"project-alpha/internal/sshkeys"
)

const (
	JumpUser              = "alpha-jump"
	WorkerUser            = "alpha-worker"
	installationDirectory = "/var/lib/project-alpha-jump"
	readerExecutable      = "/usr/local/libexec/project-alpha-jump"
	keyFormat             = 2
	installationFormat    = 3
	maxKeyFile            = 4 << 20
)

type installation struct {
	Version     int      `json:"version"`
	ControlKeys []string `json:"control_keys"`
	ControlURL  string   `json:"control_url"`
	ListenHost  string   `json:"listen_host"`
	StatusPort  int      `json:"status_port"`
	JumpUID     int      `json:"jump_uid"`
	JumpGID     int      `json:"jump_gid"`
	WorkerUID   int      `json:"worker_uid"`
	WorkerGID   int      `json:"worker_gid"`
}
type keySnapshot struct {
	Version int               `json:"version"`
	Keys    map[string]string `json:"keys"`
}
type keyStore struct {
	path   string
	owner  int
	lookup func(string) (shareAccount, error)
}

type shareAccount struct {
	name, home string
	uid, gid   int
}

func (c installation) accounts() [2]shareAccount {
	return [2]shareAccount{{JumpUser, jumpHome, c.JumpUID, c.JumpGID}, {WorkerUser, workerHome, c.WorkerUID, c.WorkerGID}}
}

func lookupShareAccount(name string) (shareAccount, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return shareAccount{}, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return shareAccount{}, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return shareAccount{}, err
	}
	return shareAccount{name, u.HomeDir, uid, gid}, nil
}

func systemKeyStore() keyStore {
	return keyStore{path: installationDirectory, owner: 0, lookup: lookupShareAccount}
}

func strictJSON(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("JSON 包含额外数据")
	}
	return nil
}

func validPrivateFile(info os.FileInfo, uid, gid int, forbidden os.FileMode) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && st.Nlink == 1 && int(st.Uid) == uid &&
		(gid < 0 || int(st.Gid) == gid) && info.Mode().Perm()&forbidden == 0
}

func readPrivateFile(r *os.Root, name string, uid, gid int, forbidden os.FileMode, limit int64) ([]byte, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !validPrivateFile(info, uid, gid, forbidden) {
		return nil, fmt.Errorf("%s 文件类型、属主或权限无效", name)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s 文件过大", name)
	}
	return raw, err
}

func (s keyStore) readManifest() (*os.Root, []byte, error) {
	canonical, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return nil, nil, err
	}
	if canonical != filepath.Clean(s.path) {
		return nil, nil, fmt.Errorf("安装目录不能经过符号链接")
	}
	r, err := os.OpenRoot(s.path)
	if err != nil {
		return nil, nil, err
	}
	var raw []byte
	check := func() error {
		info, e := r.Stat(".")
		if e != nil {
			return e
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != s.owner || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("安装目录属主或权限无效")
		}
		raw, e = readPrivateFile(r, "installation.json", s.owner, -1, 0o022, 16384)
		return e
	}
	if err = check(); err != nil {
		r.Close()
		return nil, nil, err
	}
	return r, raw, nil
}

func (s keyStore) open() (*os.Root, installation, error) {
	var c installation
	r, raw, err := s.readManifest()
	if err != nil {
		return nil, c, err
	}
	check := func() error {
		var e error
		if e = strictJSON(raw, &c); e != nil {
			return fmt.Errorf("跳板安装格式无效，请使用新数据目录: %w", e)
		}
		if validateControlKeys(c.ControlKeys) != nil || c.Version != installationFormat || c.JumpUID <= 0 || c.JumpGID <= 0 || c.WorkerUID <= 0 || c.WorkerGID <= 0 || c.WorkerUID == c.JumpUID || c.StatusPort < 1024 || c.StatusPort > 65535 {
			return fmt.Errorf("跳板安装格式无效或版本不匹配，请使用新数据目录")
		}
		if _, e = platform.InternalIP(c.ListenHost); e != nil {
			return e
		}
		if _, e = proxyTarget(c.ControlURL); e != nil {
			return e
		}
		for _, expected := range c.accounts() {
			current, e := s.lookup(expected.name)
			if e != nil || current.uid != expected.uid || current.gid != expected.gid {
				return fmt.Errorf("%s 系统身份不匹配", expected.name)
			}
		}
		return nil
	}
	if err = check(); err != nil {
		r.Close()
		return nil, c, err
	}
	return r, c, nil
}

func openKeys(r *os.Root, c installation) (*os.Root, error) {
	info, err := r.Lstat("keys")
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o750 || info.Mode()&os.ModeSetgid == 0 || int(st.Uid) != c.WorkerUID || int(st.Gid) != c.JumpGID {
		return nil, fmt.Errorf("公钥目录属主或权限无效")
	}
	return r.OpenRoot("keys")
}

func validateSnapshot(v keySnapshot, controlKeys []string) error {
	if v.Version != keyFormat || v.Keys == nil {
		return fmt.Errorf("公钥格式不匹配，请使用新数据目录")
	}
	for id, key := range v.Keys {
		normal, err := sshkeys.Normalize(key)
		if !sshkeys.ID.MatchString(id) || err != nil || normal != key {
			return fmt.Errorf("公钥清单包含无效条目")
		}
		if slices.Contains(controlKeys, key) {
			return fmt.Errorf("管理公钥不能作为成员公钥")
		}
	}
	return nil
}

func loadSnapshot(r *os.Root, c installation) (keySnapshot, error) {
	var v keySnapshot
	raw, err := readPrivateFile(r, "keys.json", c.WorkerUID, c.JumpGID, 0o037, maxKeyFile)
	if os.IsNotExist(err) {
		return keySnapshot{Version: keyFormat, Keys: map[string]string{}}, nil
	}
	if err != nil {
		return v, err
	}
	if err = strictJSON(raw, &v); err != nil {
		return v, err
	}
	return v, validateSnapshot(v, c.ControlKeys)
}

func updateKeys(r *os.Root, c installation, change func(*keySnapshot) error) (keySnapshot, error) {
	if os.Geteuid() != c.WorkerUID {
		return keySnapshot{}, fmt.Errorf("公钥管理必须以 alpha-worker 运行")
	}
	k, err := openKeys(r, c)
	if err != nil {
		return keySnapshot{}, err
	}
	defer k.Close()
	lock, err := lockKeyFiles(k, c)
	if err != nil {
		return keySnapshot{}, err
	}
	defer lock.Close()
	// A local administrator may have appended a control key since open().
	current, err := readInstallation(r, c)
	if err != nil {
		return keySnapshot{}, err
	}
	c.ControlKeys = current.ControlKeys
	v, err := loadSnapshot(k, c)
	if err != nil {
		return v, err
	}
	if err = change(&v); err != nil {
		return v, err
	}
	if err = validateSnapshot(v, c.ControlKeys); err != nil {
		return v, err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return v, err
	}
	if len(raw) > maxKeyFile {
		return v, fmt.Errorf("公钥清单已满")
	}
	name := ".keys-" + platform.RandomHex(16)
	f, err := k.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return v, err
	}
	defer k.Remove(name)
	_, err = f.Write(raw)
	if err == nil {
		err = f.Chmod(0o640)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return v, err
	}
	if closeErr != nil {
		return v, closeErr
	}
	if err = k.Rename(name, "keys.json"); err != nil {
		return v, err
	}
	dir, err := k.Open(".")
	if err != nil {
		return v, err
	}
	defer dir.Close()
	return v, dir.Sync()
}

func (s keyStore) authorizedKeys(name, uid string, out io.Writer) error {
	r, c, err := s.open()
	if err != nil {
		return err
	}
	defer r.Close()
	if name != JumpUser || uid != strconv.Itoa(c.JumpUID) {
		return fmt.Errorf("SSH 查询身份不匹配")
	}
	k, err := openKeys(r, c)
	if err != nil {
		return err
	}
	defer k.Close()
	v, err := loadSnapshot(k, c)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(v.Keys))
	for id := range v.Keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, err = fmt.Fprintln(out, `restrict,port-forwarding,command="/bin/false" `+v.Keys[id]+" project-alpha:"+id); err != nil {
			return err
		}
	}
	return nil
}
