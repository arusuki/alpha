package linkhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"project-alpha/internal/containerorigin"
	link "project-alpha/internal/interconnect"
	"project-alpha/internal/platform"
)

type hostExec struct{ install installation }

func (h *hostExec) run(ctx context.Context, ns *os.File, input, tool string, args ...string) (string, error) {
	// Use only host binaries, a clean environment and the pinned network namespace.
	path := ""
	for _, dir := range []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"} {
		p := filepath.Join(dir, tool)
		if st, e := os.Stat(p); e == nil && st.Mode().IsRegular() {
			path = p
			break
		}
	}
	if path == "" {
		return "", fmt.Errorf("宿主机缺少 %s", tool)
	}
	if ns != nil {
		args = append([]string{"--net=/proc/self/fd/3", "--", path}, args...)
		path = "/usr/bin/nsenter"
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=/root", "DOCKER_CONFIG=/var/empty"}
	if ns != nil {
		cmd.ExtraFiles = []*os.File{ns}
	}
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %.600s", tool, err, stderr.String())
	}
	return string(b), nil
}

func (h *hostExec) docker(ctx context.Context, args ...string) (string, error) {
	return h.run(ctx, nil, "", "docker", append([]string{"--host", "unix://" + h.install.Socket}, args...)...)
}

func (h *hostExec) info(ctx context.Context) (string, error) {
	path, err := trustedSocket("unix://" + h.install.Socket)
	if err != nil {
		return "", err
	}
	if path != h.install.Socket {
		return "", fmt.Errorf("已安装的 Docker socket 身份改变")
	}
	out, err := h.docker(ctx, "info", "--format", "{{json .}}")
	if err != nil {
		return "", err
	}
	var v struct {
		ID, OSType, ServerVersion string
		FirewallBackend           *struct{ Driver string }
		SecurityOptions           []string
	}
	if err = json.Unmarshal([]byte(out), &v); err != nil {
		return "", err
	}
	major, _, _ := strings.Cut(v.ServerVersion, ".")
	n, _ := strconv.Atoi(major)
	if n < 28 || v.OSType != "linux" || v.ID == "" || slices.Contains(v.SecurityOptions, "name=rootless") || (v.FirewallBackend != nil && v.FirewallBackend.Driver != "iptables") {
		return "", fmt.Errorf("需要 rootful Linux Docker 28+ 和 iptables 后端")
	}
	for _, chain := range []string{"DOCKER-USER", "DOCKER-FORWARD"} {
		if _, err = h.run(ctx, nil, "", "iptables", "-w", "5", "-C", "FORWARD", "-j", chain); err != nil {
			return "", fmt.Errorf("Docker iptables 转发未就绪: %w", err)
		}
	}
	forwarding, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil || strings.TrimSpace(string(forwarding)) != "1" {
		return "", fmt.Errorf("宿主机 IPv4 转发未启用")
	}

	return v.ID, nil
}

func localInterface(addr netip.Addr) (string, error) {
	if !addr.Is4() || !addr.IsGlobalUnicast() {
		return "", fmt.Errorf("容器互联需要节点配置有效的内网 IPv4 地址")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || !interfaceName.MatchString(i.Name) {
			continue
		}
		addrs, e := i.Addrs()
		if e != nil {
			return "", e
		}
		for _, a := range addrs {
			p, e := netip.ParsePrefix(a.String())
			if e == nil && p.Addr() == addr {
				return i.Name, nil
			}
		}
	}
	return "", fmt.Errorf("内网 IP %s 未绑定到本机有效接口", addr)
}

func (h *hostExec) verifyDaemon(ctx context.Context) error {
	db, err := platform.OpenExistingDatabase(h.install.Directory, true)
	if err != nil {
		return err
	}
	path, err := configuredSocket(db)
	db.SQL.Close()
	if err != nil {
		return err
	}
	if path != h.install.Socket {
		return fmt.Errorf("worker 的 Docker 套接字已改变，请核实节点的互联初始化")
	}
	daemon, err := h.info(ctx)
	if err != nil {
		return err
	}
	if daemon != h.install.Daemon {
		return fmt.Errorf("Docker daemon 身份已改变")
	}
	return nil
}

func (h *hostExec) verifyRecord(ctx context.Context, e link.Endpoint) error {
	db, err := platform.OpenExistingDatabase(h.install.Directory, true)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	id, err := db.CheckMode("worker")
	if err != nil {
		return err
	}
	if id != e.Node {
		return fmt.Errorf("worker 数据库身份不匹配")
	}
	identity, err := platform.ReadLinkIdentity(db.SQL, e.Container)
	if err != nil {
		return fmt.Errorf("无法确认已接管容器: %w", err)
	}
	path, err := trustedSocket(identity.Endpoint)
	if err != nil {
		return err
	}
	if identity.Owner != e.Owner || identity.Daemon != h.install.Daemon || path != h.install.Socket || identity.Network != "bridge" {
		return fmt.Errorf("容器归属、网络或 daemon 不匹配")
	}
	raw, err := h.docker(ctx, "container", "inspect", e.Container)
	if err != nil {
		return err
	}
	c, err := containerorigin.ParseInspection(raw, e.Container)
	if err != nil {
		return err
	}
	if !c.MatchesFingerprint(identity.Fingerprint) {
		return fmt.Errorf("已接管容器配置指纹不匹配")
	}
	return nil
}

type route struct {
	Dst, Dev, Gateway, Prefsrc string
	Protocol                   json.RawMessage
}

func (r route) owned(o ownedRoute) bool {
	return strings.Trim(string(r.Protocol), "\"") == "242" && strings.TrimSuffix(r.Dst, "/32") == o.Dest && r.Dev == o.Dev && r.Gateway == o.Gateway && (o.Source == "" || r.Prefsrc == o.Source)
}

func (h *hostExec) routes(ctx context.Context, ns *os.File, args ...string) ([]route, error) {
	s, e := h.run(ctx, ns, "", "ip", append([]string{"-j", "-4", "route", "show"}, args...)...)
	if e != nil {
		return nil, e
	}
	var rows []route
	e = json.Unmarshal([]byte(s), &rows)
	return rows, e
}

type network struct {
	ID, Name, Driver string
	Labels, Options  map[string]string
	EnableIPv6       bool
	IPAM             struct {
		Config []struct{ Subnet, Gateway string }
	}
	Containers map[string]struct{ IPv4Address string }
}

func (h *hostExec) networks(ctx context.Context) ([]network, error) {
	s, err := h.docker(ctx, "network", "ls", "-q", "--no-trunc")
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(s)
	if len(ids) == 0 {
		return nil, nil
	}
	s, err = h.docker(ctx, append([]string{"network", "inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var list []network
	err = json.Unmarshal([]byte(s), &list)
	return list, err
}

type inspect struct {
	ID    string
	State struct {
		Pid     int
		Running bool
	}
	HostConfig      struct{ NetworkMode string }
	NetworkSettings struct {
		SandboxKey string
		Networks   map[string]struct {
			NetworkID, IPAddress, MacAddress string
			GwPriority                       int
		}
	}
}

func (h *hostExec) inspect(ctx context.Context, id string) (inspect, error) {
	var rows []inspect
	s, err := h.docker(ctx, "inspect", "--type", "container", id)
	if err == nil {
		err = json.Unmarshal([]byte(s), &rows)
	}
	if err != nil {
		return inspect{}, err
	}
	if len(rows) != 1 || rows[0].ID != id || rows[0].HostConfig.NetworkMode != "bridge" {
		return inspect{}, fmt.Errorf("容器或 bridge 身份无效")
	}
	return rows[0], nil
}

var sandboxKey = regexp.MustCompile("^/(var/)?run/docker/netns/[a-f0-9]{12,64}$")

// runningNamespace returns a nil handle for a verified stopped container.
func (h *hostExec) runningNamespace(ctx context.Context, id string) (*os.File, inspect, error) {
	c, err := h.inspect(ctx, id)
	if err != nil {
		return nil, c, err
	}
	if !c.State.Running && c.State.Pid == 0 {
		return nil, c, nil
	}
	if !c.State.Running || c.State.Pid <= 1 || !sandboxKey.MatchString(c.NetworkSettings.SandboxKey) {
		return nil, c, fmt.Errorf("无法确认运行中容器的网络 namespace")
	}
	ns, err := os.Open(c.NetworkSettings.SandboxKey)
	if err != nil {
		return nil, c, err
	}
	pinned, e := ns.Stat()
	proc, f := os.Stat(fmt.Sprintf("/proc/%d/ns/net", c.State.Pid))
	self, g := os.Stat("/proc/self/ns/net")
	current, v := h.inspect(ctx, id)
	if e != nil || f != nil || g != nil || v != nil || current.State.Pid != c.State.Pid || current.NetworkSettings.SandboxKey != c.NetworkSettings.SandboxKey || !os.SameFile(pinned, proc) || os.SameFile(pinned, self) {
		ns.Close()
		return nil, c, fmt.Errorf("容器网络 namespace 身份改变")
	}
	return ns, c, nil
}

func (h *hostExec) direct(ctx context.Context, nic string, peer netip.Addr) error {
	s, err := h.run(ctx, nil, "", "ip", "-j", "-4", "route", "get", peer.String())
	if err != nil {
		return err
	}
	var rows []route
	if json.Unmarshal([]byte(s), &rows) != nil || len(rows) != 1 || rows[0].Dev != nic || rows[0].Gateway != "" {
		return fmt.Errorf("对端 %s 不是 %s 的直接下一跳", peer, nic)
	}
	return nil
}

func (h *hostExec) sourceMACs(ctx context.Context, c link.Config, nic string) (map[link.Ref]string, error) {
	result := map[link.Ref]string{}
	peers := map[netip.Addr]string{}
	for _, e := range c.Endpoints {
		var value string
		if e.Node == c.Node {
			ins, err := h.inspect(ctx, e.Container)
			if err != nil {
				return nil, err
			}
			value = ins.NetworkSettings.Networks[e.Network()].MacAddress
		} else if cached := peers[e.Internal]; cached != "" {
			value = cached
		} else {
			if err := h.direct(ctx, nic, e.Internal); err != nil {
				return nil, err
			}
			// Resolve the neighbor on this interface. ICMP may be filtered independently of ARP.
			read := func() string {
				s, err := h.run(ctx, nil, "", "ip", "-j", "neigh", "show", "to", e.Internal.String(), "dev", nic)
				var ns []struct {
					LLAddr string
					State  []string
				}
				if err != nil || json.Unmarshal([]byte(s), &ns) != nil || len(ns) != 1 || slices.Contains(ns[0].State, "FAILED") || slices.Contains(ns[0].State, "INCOMPLETE") {
					return ""
				}
				return ns[0].LLAddr
			}
			value = read()
			if value == "" {
				_, _ = h.run(ctx, nil, "", "ping", "-n", "-c", "1", "-W", "1", "-I", nic, e.Internal.String())
				value = read()
			}
			peers[e.Internal] = value
		}
		mac, err := net.ParseMAC(value)
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("无法核实端点 %s 的二层来源", e.IP)
		}
		result[e.Ref] = mac.String()
	}
	return result, nil
}

func (h *hostExec) route(ctx context.Context, ns *os.File, r ownedRoute, remove bool) error {
	rows, err := h.routes(ctx, ns, "exact", r.Dest+"/32")
	if err != nil {
		return err
	}
	for _, existing := range rows {
		if !existing.owned(r) {
			return fmt.Errorf("已有路由 %s 归属不符", r.Dest)
		}
		if !remove {
			return nil
		}
	}
	if remove && len(rows) == 0 {
		return nil
	}
	action := "add"
	if remove {
		action = "del"
	}
	args := []string{"-4", "route", action, r.Dest + "/32", "via", r.Gateway, "dev", r.Dev, "proto", "242"}
	if r.Source != "" {
		args = append(args, "src", r.Source)
	}
	_, err = h.run(ctx, ns, "", "ip", args...)
	return err
}
