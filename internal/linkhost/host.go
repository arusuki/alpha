// Package linkhost manages the fixed root-owned helper installation and its network resources.
package linkhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"project-alpha/internal/platform"

	link "project-alpha/internal/interconnect"
)

const (
	stateDir     = "/var/lib/project-alpha-interconnect"
	ledgerFormat = 1
)

type (
	installation struct{ Worker, Daemon, Directory, User, Socket, Digest, PreviousDigest string }
	ownedRoute   struct{ Container, Dest, Gateway, Dev, Source string }
	ledger       struct {
		Format       int
		FirewallHash string
		Sources      map[string]string
		Guarded      bool
		NetworkIDs   map[string]string
		Pending      link.Config
		Endpoints    []link.Endpoint
		Routes       []ownedRoute
		Revision     int64
		Config       link.Config
	}
)

type host struct {
	exec  hostExec
	fw    firewallController
	state ledger
}

func atomicFile(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".alpha-link-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (l *ledger) save() error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicFile(stateDir+"/ledger.json", b, 0o600)
}

func read(path string, v any) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}

func load() (*host, *os.File, error) {
	h := &host{}
	h.fw.exec = &h.exec
	if os.Geteuid() != 0 {
		return nil, nil, fmt.Errorf("helper 需要通过受限 sudo 调用")
	}
	lock, err := lockState()
	if err != nil {
		return nil, nil, err
	}
	err = read(stateDir+"/install.json", &h.exec.install)
	if err == nil {
		err = read(stateDir+"/ledger.json", &h.state)
		if err != nil {
			err = fmt.Errorf("无法读取互联资源归属记录，保留已有配置: %w", err)
		} else if h.state.Format != ledgerFormat {
			err = fmt.Errorf("互联资源归属记录格式不受支持，保留已有配置")
		}
	}
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	return h, lock, nil
}

func Serve(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	h, lock, err := load()
	if err != nil {
		return err
	}
	defer lock.Close()
	if slices.Equal(args, []string{"guard"}) {
		if len(h.state.Endpoints) == 0 {
			return nil
		}
		return h.guard(ctx, nil)
	}
	if len(args) != 0 {
		return fmt.Errorf("无效的 helper 参数")
	}
	var req link.Request
	dec := json.NewDecoder(io.LimitReader(in, 4<<20))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&req); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("无效的 helper 请求")
	}
	if err := h.validateRequest(req); err != nil {
		return err
	}
	if req.Operation == "apply" || req.Operation == "guard" {
		if err = h.guard(ctx, nil); err != nil {
			return err
		}
	}
	status := link.Status{Protocol: link.Protocol}
	if req.Operation != "guard" {
		if err = h.exec.verifyDaemon(ctx); err != nil {
			return err
		}
		if req.Operation != "apply" || len(req.Config.Endpoints) > 0 {
			status.Interface, err = localInterface(req.Config.Internal)
			if err != nil {
				return err
			}
		}
		if err = h.execute(ctx, req, status.Interface); err != nil {
			return err
		}
		status.Daemon, status.Firewall, status.Applied = h.exec.install.Daemon, "iptables", h.state.Revision
	}
	return json.NewEncoder(out).Encode(status)
}

func (h *host) validateRequest(req link.Request) error {
	c := req.Config
	if c.Protocol != link.Protocol {
		return fmt.Errorf("helper 协议不匹配，请管理员运行 interconnect init 更新")
	}
	if c.Node != h.exec.install.Worker {
		return fmt.Errorf("worker 身份不匹配")
	}
	if req.Operation == "apply" {
		if err := c.Validate(); err != nil {
			return err
		}
		if c.Revision < h.state.Revision || c.Revision < h.state.Pending.Revision || (c.Revision == h.state.Pending.Revision && !reflect.DeepEqual(c, h.state.Pending)) {
			return fmt.Errorf("配置版本过期或内容不一致")
		}
	}
	return nil
}

func (h *host) execute(ctx context.Context, req link.Request, nic string) error {
	c := req.Config
	switch req.Operation {
	case "check":
		if !link.ValidPool(c.Pool) {
			return fmt.Errorf("无效的 IPv4 单播地址池")
		}
		if err := h.conflicts(ctx, c.Pool); err != nil || len(h.state.Endpoints) == 0 {
			return err
		}
		if h.state.Guarded {
			return fmt.Errorf("默认拒绝保护已启用，等待配置恢复")
		}
		return h.observed(ctx)
	case "apply":
		return h.apply(ctx, c, nic, nil)
	case "refresh":
		return h.refresh(ctx, c, nic, req.Container)
	case "probe":
		return h.probe(ctx, req.Probe, c)
	default:
		return fmt.Errorf("未知的结构化网络操作")
	}
}

func (h *host) refresh(ctx context.Context, c link.Config, nic, container string) error {
	// During a Docker lifecycle event, retain the previously verified
	// grants between other endpoints while reconciling the changed one.
	if h.state.Guarded || !reflect.DeepEqual(c, h.state.Config) || !reflect.DeepEqual(c, h.state.Pending) {
		return fmt.Errorf("互联配置待恢复")
	}
	if !slices.ContainsFunc(c.Local(), func(e link.Endpoint) bool { return e.Container == container }) {
		return fmt.Errorf("未知本地互联端点")
	}
	for _, r := range h.state.Routes {
		if r.Container == "" && r.Dev != nic {
			return fmt.Errorf("内网接口已改变，需要完整恢复")
		}
	}
	digest, err := h.fw.digest(ctx)
	if err != nil || digest != h.state.FirewallHash {
		return fmt.Errorf("互联防火墙需要完整恢复")
	}
	running := slices.DeleteFunc(c.Local(), func(e link.Endpoint) bool {
		return e.Container == container || h.state.Sources[e.IP.String()] == ""
	})
	unchanged := liveConfig(c, running)
	sources := make(map[link.Ref]string)
	for _, e := range unchanged.Endpoints {
		mac := h.state.Sources[e.IP.String()]
		if mac == "" {
			return fmt.Errorf("缺少已确认的端点来源")
		}
		sources[e.Ref] = mac
	}
	keep := policy(unchanged, nic, sources)
	if err := h.guard(ctx, keep); err != nil {
		return err
	}
	return h.apply(ctx, c, nic, keep)
}

func (h *host) guard(ctx context.Context, keep *firewallPolicy) error {
	h.state.Guarded = true
	if err := h.state.save(); err != nil {
		return err
	}
	return h.fw.apply(ctx, h.state.Endpoints, keep, false)
}

func lockState() (*os.File, error) {
	f, err := os.OpenFile(stateDir+"/lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Resolve the worker setting only for comparison. Privileged Docker calls use
// the canonical socket pinned in the root-owned installation record.
func configuredSocket(db *platform.Database) (string, error) {
	endpoint, err := platform.ContainerEndpoint(db.SQL)
	if err != nil {
		return "", err
	}
	return trustedSocket(endpoint)
}

func trustedSocket(endpoint string) (string, error) {
	path, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", fmt.Errorf("需要本机 Docker Unix 套接字")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if st.Mode()&os.ModeSocket == 0 || st.Sys().(*syscall.Stat_t).Uid != 0 {
		return "", fmt.Errorf("需要 root 所有的本机 Docker 套接字")
	}
	for parent := filepath.Dir(real); ; parent = filepath.Dir(parent) {
		st, err = os.Stat(parent)
		if err != nil {
			return "", err
		}
		if st.Sys().(*syscall.Stat_t).Uid != 0 || st.Mode().Perm()&0o022 != 0 {
			return "", fmt.Errorf("Docker 套接字目录必须由 root 管理: %s", parent)
		}
		if parent == "/" {
			break
		}
	}
	return real, nil
}
