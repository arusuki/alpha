package linkhost

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	link "project-alpha/internal/interconnect"
)

const (
	ownerLabel = "org.project-alpha.interconnect.worker"
	idLabel    = "org.project-alpha.interconnect.container"
)

func (h *host) owned(n network, e link.Endpoint) bool {
	if id := h.state.NetworkIDs[e.Container]; id != "" && n.ID != id {
		return false
	}
	if n.Driver != "bridge" || n.Name != e.Network() || n.EnableIPv6 || len(n.IPAM.Config) != 1 {
		return false
	}
	if n.Labels[ownerLabel] != h.exec.install.Worker || n.Labels[idLabel] != e.Container {
		return false
	}
	return n.Options["com.docker.network.bridge.name"] == e.Bridge() &&
		n.Options["com.docker.network.bridge.gateway_mode_ipv4"] == "routed" &&
		n.IPAM.Config[0].Subnet == e.Subnet().String() &&
		n.IPAM.Config[0].Gateway == e.Subnet().Addr().Next().String()
}

func routePrefix(s string) (netip.Prefix, error) {
	if a, e := netip.ParseAddr(s); e == nil {
		return netip.PrefixFrom(a, 32), nil
	}
	return netip.ParsePrefix(s)
}

func (h *host) conflicts(ctx context.Context, pool netip.Prefix) error {
	nets, err := h.exec.networks(ctx)
	if err != nil {
		return err
	}
	bridges := map[string]netip.Prefix{}
	for _, n := range nets {
		i := slices.IndexFunc(h.state.Endpoints, func(e link.Endpoint) bool { return h.owned(n, e) })
		if i >= 0 {
			e := h.state.Endpoints[i]
			bridges[e.Bridge()] = e.Subnet()
			for id := range n.Containers {
				if id != e.Container {
					return fmt.Errorf("专用网络 %s 接入了其他容器", n.Name)
				}
			}
			continue
		}
		for _, p := range n.IPAM.Config {
			if subnet, err := netip.ParsePrefix(p.Subnet); err == nil && pool.Overlaps(subnet) {
				return fmt.Errorf("互联地址池与 Docker 网络 %s (%s) 重叠", n.Name, p.Subnet)
			}
		}
	}
	routes, err := h.exec.routes(ctx, nil, "table", "all")
	if err != nil {
		return err
	}
	for _, r := range routes {
		p, e := routePrefix(r.Dst)
		if e != nil || !pool.Overlaps(p) {
			continue
		}
		if own, ok := bridges[r.Dev]; ok && own.Contains(p.Addr()) && p.Bits() >= own.Bits() {
			continue
		}
		if slices.ContainsFunc(h.state.Routes, func(o ownedRoute) bool { return o.Container == "" && r.owned(o) }) {
			continue
		}
		return fmt.Errorf("地址池与宿主机路由 %s dev %s 冲突", p, r.Dev)
	}
	return nil
}

func (h *host) endpointNetwork(ctx context.Context, e link.Endpoint, remove bool) (network, error) {
	nets, err := h.exec.networks(ctx)
	if err != nil {
		return network{}, err
	}
	for _, n := range nets {
		if n.Name != e.Network() {
			continue
		}
		if !h.owned(n, e) {
			return n, fmt.Errorf("网络 %s 归属或配置改变", n.Name)
		}
		for id, a := range n.Containers {
			if id != e.Container || a.IPv4Address != e.IP.String()+"/30" {
				return n, fmt.Errorf("专用网络附加状态与容器身份不一致")
			}
		}
		if remove {
			return n, h.removeNetwork(ctx, e, n.ID)
		}
		if h.state.NetworkIDs[e.Container] == "" {
			err = h.rememberNetwork(e.Container, n.ID)
		}
		return n, err
	}
	if remove {
		if _, err := os.Stat("/sys/class/net/" + e.Bridge()); !os.IsNotExist(err) {
			return network{}, fmt.Errorf("网络已消失但接口 %s 未完成清理", e.Bridge())
		}
		return network{}, nil
	}
	if _, err := os.Stat("/sys/class/net/" + e.Bridge()); err == nil || !os.IsNotExist(err) {
		return network{}, fmt.Errorf("宿主接口已被占用: %s", e.Bridge())
	}
	id, err := h.exec.docker(ctx, "network", "create", "--driver", "bridge", "--subnet", e.Subnet().String(), "--gateway", e.Subnet().Addr().Next().String(), "--opt", "com.docker.network.bridge.gateway_mode_ipv4=routed", "--opt", "com.docker.network.bridge.enable_icc=false", "--opt", "com.docker.network.bridge.name="+e.Bridge(), "--label", ownerLabel+"="+h.exec.install.Worker, "--label", idLabel+"="+e.Container, e.Network())
	if err != nil {
		return network{}, err
	}
	n := network{ID: strings.TrimSpace(id)}
	return n, h.rememberNetwork(e.Container, n.ID)
}

func (h *host) rememberNetwork(container, id string) error {
	if h.state.NetworkIDs == nil {
		h.state.NetworkIDs = map[string]string{}
	}
	h.state.NetworkIDs[container] = id
	return h.state.save()
}

func (h *host) removeNetwork(ctx context.Context, e link.Endpoint, id string) error {
	// Stopped containers retain NetworkSettings after Docker removes live
	// endpoints. Disconnect by ID first so their next start remains possible.
	ref, err := h.exec.docker(ctx, "ps", "-aq", "--no-trunc", "--filter", "id="+e.Container)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ref) == e.Container {
		ins, err := h.exec.inspect(ctx, e.Container)
		if err != nil {
			return err
		}
		if endpoint, ok := ins.NetworkSettings.Networks[e.Network()]; ok {
			if endpoint.NetworkID != id {
				return fmt.Errorf("待清理容器的网络身份已改变")
			}
			if _, err = h.exec.docker(ctx, "network", "disconnect", id, e.Container); err != nil {
				return err
			}
		}
	}
	_, err = h.exec.docker(ctx, "network", "rm", id)
	return err
}

func gatewayPriority(c inspect, e link.Endpoint) (int, error) {
	original, ok := c.NetworkSettings.Networks["bridge"]
	if !ok || original.IPAddress == "" {
		return 0, fmt.Errorf("缺少有效原 bridge 默认网关")
	}
	lowest := original.GwPriority
	for name, ep := range c.NetworkSettings.Networks {
		if name != e.Network() && ep.GwPriority < lowest {
			lowest = ep.GwPriority
		}
	}
	if lowest <= math.MinInt32 {
		return 0, fmt.Errorf("原网关优先级已达下限，无法附加更低优先级的网络")
	}
	return lowest - 1, nil
}

func (h *host) attach(ctx context.Context, e link.Endpoint, pool netip.Prefix) (*os.File, string, error) {
	ns, c, err := h.exec.runningNamespace(ctx, e.Container)
	if err != nil || ns == nil {
		return nil, "", err
	}
	fail := func(err error) (*os.File, string, error) {
		ns.Close()
		return nil, "", err
	}
	priority, err := gatewayPriority(c, e)
	if err != nil {
		return fail(err)
	}
	baseline, err := h.exec.run(ctx, ns, "", "ip", "-4", "route", "show", "default")
	if err != nil || strings.TrimSpace(baseline) == "" {
		return fail(fmt.Errorf("原默认路由不可用"))
	}
	if _, attached := c.NetworkSettings.Networks[e.Network()]; !attached {
		if err = h.namespaceConflicts(ctx, ns, e, pool, ""); err != nil {
			return fail(err)
		}
	}
	n, err := h.endpointNetwork(ctx, e, false)
	if err != nil {
		return fail(err)
	}
	a, attached := c.NetworkSettings.Networks[e.Network()]
	if !attached {
		if _, err = h.exec.docker(ctx, "network", "connect", "--gw-priority", strconv.Itoa(priority), "--ip", e.IP.String(), n.ID, e.Container); err != nil {
			return fail(err)
		}
		c, err = h.exec.inspect(ctx, e.Container)
		if err != nil {
			return fail(err)
		}
		a = c.NetworkSettings.Networks[e.Network()]
	}
	if a.IPAddress != e.IP.String() || a.NetworkID != n.ID || a.GwPriority != priority {
		return fail(fmt.Errorf("专用网络 ID、地址或网关优先级不匹配"))
	}
	after, err := h.exec.run(ctx, ns, "", "ip", "-4", "route", "show", "default")
	if err != nil || after != baseline {
		return fail(fmt.Errorf("附加网络后的默认路由异常"))
	}
	out, err := h.exec.run(ctx, ns, "", "ip", "-j", "-4", "addr")
	if err != nil {
		return fail(err)
	}
	var ifs []struct {
		Ifname string
		Addrs  []struct{ Local string } `json:"addr_info"`
	}
	if err = json.Unmarshal([]byte(out), &ifs); err != nil {
		return fail(err)
	}
	dev := ""
	for _, i := range ifs {
		for _, a := range i.Addrs {
			if a.Local == e.IP.String() {
				dev = i.Ifname
			}
		}
	}
	if !interfaceName.MatchString(dev) {
		return fail(fmt.Errorf("找不到专用容器接口"))
	}
	if err = h.namespaceConflicts(ctx, ns, e, pool, dev); err != nil {
		return fail(err)
	}
	return ns, dev, nil
}

func (h *host) namespaceConflicts(ctx context.Context, ns *os.File, e link.Endpoint, pool netip.Prefix, dev string) error {
	rs, err := h.exec.routes(ctx, ns, "table", "all")
	if err != nil {
		return err
	}
	for _, r := range rs {
		p, er := routePrefix(r.Dst)
		if er != nil || !pool.Overlaps(p) {
			continue
		}
		if r.Dev == dev && e.Subnet().Contains(p.Addr()) && p.Bits() >= 30 {
			continue
		}
		if slices.ContainsFunc(h.state.Routes, func(o ownedRoute) bool { return o.Container == e.Container && r.owned(o) }) {
			continue
		}
		return fmt.Errorf("容器已有路由 %s dev %s 与互联地址池冲突", p, r.Dev)
	}
	return nil
}

type namespaces map[string]*os.File

func (spaces namespaces) close() {
	for _, ns := range spaces {
		ns.Close()
	}
}

func (h *host) apply(ctx context.Context, c link.Config, nic string, keep *firewallPolicy) error {
	local := c.Local()
	if err := h.reserveEndpoints(ctx, c, local); err != nil {
		return err
	}
	if err := h.fw.apply(ctx, h.state.Endpoints, keep, false); err != nil {
		return err
	}
	if err := h.fw.apply(ctx, h.state.Endpoints, keep, true); err != nil {
		return err
	}

	spaces := namespaces{}
	defer spaces.close()
	devs := map[string]string{}
	var running []link.Endpoint
	for _, e := range local {
		ns, dev, err := h.attach(ctx, e, c.Pool)
		if err != nil {
			return err
		}
		if ns != nil {
			spaces[e.Container] = ns
			devs[e.Container] = dev
			running = append(running, e)
		}
	}
	live := liveConfig(c, running)
	desired := plannedRoutes(live, devs, nic)
	if err := h.applyRoutes(ctx, spaces, desired); err != nil {
		return err
	}
	if err := h.withdrawNetworks(ctx, local); err != nil {
		return err
	}
	if err := h.recheckNamespaces(ctx, local, spaces); err != nil {
		return err
	}
	return h.activate(ctx, c, live, nic, desired)
}

func (h *host) reserveEndpoints(ctx context.Context, c link.Config, local []link.Endpoint) error {
	// A retry must see resources from the previous and interrupted configurations.
	h.state.Pending = c
	if err := h.state.save(); err != nil {
		return err
	}
	if len(local) > 0 {
		if err := h.conflicts(ctx, c.Pool); err != nil {
			return err
		}
	}
	for _, e := range local {
		if err := h.exec.verifyRecord(ctx, e); err != nil {
			return err
		}
		reserved := false
		for _, old := range h.state.Endpoints {
			if (old.Ref == e.Ref) != (old.IP == e.IP) {
				return fmt.Errorf("请先退出原端点再分配新地址")
			}
			if old.Ref == e.Ref {
				reserved = true
			}
		}
		if reserved {
			continue
		}
		nets, err := h.exec.networks(ctx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(nets, func(n network) bool {
			return n.Name == e.Network() || n.Options["com.docker.network.bridge.name"] == e.Bridge()
		}) {
			return fmt.Errorf("专用网络或接口名称已被占用: %s", e.Network())
		}
		if _, err = os.Stat("/sys/class/net/" + e.Bridge()); !os.IsNotExist(err) {
			return fmt.Errorf("专用接口名称已被占用: %s", e.Bridge())
		}
		h.state.Endpoints = append(h.state.Endpoints, e)
	}
	return h.state.save()
}

func plannedRoutes(live link.Config, devs map[string]string, nic string) []ownedRoute {
	byRef := map[link.Ref]link.Endpoint{}
	for _, e := range live.Endpoints {
		byRef[e.Ref] = e
	}
	var desired []ownedRoute
	seen := map[ownedRoute]bool{}
	add := func(r ownedRoute) {
		if !seen[r] {
			desired = append(desired, r)
			seen[r] = true
		}
	}
	for _, l := range live.Connections {
		for _, pair := range [][2]link.Ref{{l.A, l.B}, {l.B, l.A}} {
			a, b := byRef[pair[0]], byRef[pair[1]]
			if a.Node != live.Node {
				continue
			}
			add(ownedRoute{a.Container, b.IP.String(), a.Subnet().Addr().Next().String(), devs[a.Container], a.IP.String()})
			if b.Node != live.Node {
				add(ownedRoute{"", b.IP.String(), b.Internal.String(), nic, ""})
			}
		}
	}
	return desired
}

func (h *host) applyRoutes(ctx context.Context, spaces namespaces, desired []ownedRoute) error {
	for _, old := range h.state.Routes {
		if slices.Contains(desired, old) {
			continue
		}
		ns := spaces[old.Container]
		if old.Container != "" && ns == nil {
			// Stopping or disconnecting the container removes its namespace routes.
			continue
		}
		if err := h.exec.route(ctx, ns, old, true); err != nil {
			return err
		}
	}
	for _, r := range desired {
		if !slices.Contains(h.state.Routes, r) {
			// A pre-existing identical foreign route is also a conflict.
			rows, err := h.exec.routes(ctx, spaces[r.Container], "exact", r.Dest+"/32")
			if err != nil {
				return err
			}
			if len(rows) != 0 {
				return fmt.Errorf("目的地址 %s 已有路由", r.Dest)
			}
			h.state.Routes = append(h.state.Routes, r)
			if err = h.state.save(); err != nil {
				return err
			}
		}
		if err := h.exec.route(ctx, spaces[r.Container], r, false); err != nil {
			return err
		}
	}
	return nil
}

func (h *host) withdrawNetworks(ctx context.Context, local []link.Endpoint) error {
	for _, old := range h.state.Endpoints {
		if slices.ContainsFunc(local, func(e link.Endpoint) bool { return old.Ref == e.Ref }) {
			continue
		}
		if _, err := h.endpointNetwork(ctx, old, true); err != nil {
			return err
		}
		delete(h.state.NetworkIDs, old.Container)
	}
	h.state.Endpoints = local
	return nil
}

func (h *host) recheckNamespaces(ctx context.Context, local []link.Endpoint, spaces namespaces) error {
	for _, e := range local {
		ns, _, err := h.exec.runningNamespace(ctx, e.Container)
		if err != nil {
			return err
		}
		if ns == nil && spaces[e.Container] == nil {
			continue
		}
		if ns == nil || spaces[e.Container] == nil {
			if ns != nil {
				ns.Close()
			}
			return fmt.Errorf("准备过程中容器运行状态已改变")
		}
		a, x := ns.Stat()
		b, y := spaces[e.Container].Stat()
		ns.Close()
		if x != nil || y != nil || !os.SameFile(a, b) {
			return fmt.Errorf("准备过程中容器 namespace 已改变")
		}
	}
	return nil
}

func (h *host) activate(ctx context.Context, c, live link.Config, nic string, desired []ownedRoute) error {
	macs, err := h.exec.sourceMACs(ctx, live, nic)
	if err != nil {
		return err
	}
	lines := policy(live, nic, macs)
	if err = h.fw.apply(ctx, h.state.Endpoints, lines, true); err != nil {
		return err
	}
	h.state.Routes = desired
	h.state.Config = c
	h.state.Revision = c.Revision
	if err := h.state.save(); err != nil {
		return err
	}
	if err = h.fw.apply(ctx, h.state.Endpoints, lines, false); err != nil {
		return err
	}
	h.state.FirewallHash, err = h.fw.digest(ctx)
	if err != nil {
		_ = h.fw.apply(ctx, h.state.Endpoints, nil, false)
		return err
	}
	h.state.Sources = map[string]string{}
	for _, e := range live.Endpoints {
		h.state.Sources[e.IP.String()] = macs[e.Ref]
	}
	h.state.Guarded = false
	if err = h.state.save(); err != nil {
		_ = h.fw.apply(ctx, h.state.Endpoints, nil, false)
		return err
	}
	return nil
}

// Keep every local reservation in the ledger and deny rules, but only install
// routes and grants for running local endpoints and their connected peers.
func liveConfig(c link.Config, running []link.Endpoint) link.Config {
	live := c
	live.Endpoints = slices.Clip(running)
	live.Connections = nil
	active := make(map[link.Ref]bool)
	for _, e := range running {
		active[e.Ref] = true
	}
	for _, l := range c.Connections {
		if !l.Enabled || l.A.Node == c.Node && !active[l.A] || l.B.Node == c.Node && !active[l.B] {
			continue
		}
		live.Connections = append(live.Connections, l)
		active[l.A] = true
		active[l.B] = true
	}
	for _, e := range c.Endpoints {
		if e.Node != c.Node && active[e.Ref] {
			live.Endpoints = append(live.Endpoints, e)
		}
	}
	return live
}

func (h *host) probe(ctx context.Context, p link.Probe, c link.Config) error {
	if c.Revision != h.state.Revision || p.Port == 0 || p.From.Node != h.exec.install.Worker {
		return fmt.Errorf("请先应用当前配置，再指定 TCP 目的端口诊断")
	}
	cfg := h.state.Config
	var a, b link.Endpoint
	for _, e := range cfg.Endpoints {
		if e.Ref == p.From {
			a = e
		}
		if e.Ref == p.To {
			b = e
		}
	}
	if !a.Valid() || !b.Valid() || !slices.ContainsFunc(cfg.Connections, func(l link.Connection) bool {
		return l.Enabled && ((l.A == a.Ref && l.B == b.Ref) || (l.B == a.Ref && l.A == b.Ref))
	}) {
		return fmt.Errorf("诊断需要已启用连接的两个端点")
	}
	ns, _, err := h.exec.runningNamespace(ctx, a.Container)
	if err != nil {
		return err
	}
	if ns == nil {
		return fmt.Errorf("源容器已停止")
	}
	defer ns.Close()
	_, err = h.exec.run(ctx, ns, "", "nc", "-n", "-z", "-w", "3", "-s", a.IP.String(), b.IP.String(), strconv.Itoa(int(p.Port)))
	return err
}

// observed checks the persisted attachments and /32 routes without changing them.
func (h *host) observed(ctx context.Context) error {
	nets, err := h.exec.networks(ctx)
	if err != nil {
		return err
	}
	spaces := namespaces{}
	defer spaces.close()
	var running []link.Endpoint
	for _, e := range h.state.Endpoints {
		if err = h.exec.verifyRecord(ctx, e); err != nil {
			return err
		}
		ns, c, err := h.exec.runningNamespace(ctx, e.Container)
		if err != nil {
			return err
		}
		if ns == nil {
			if _, active := h.state.Sources[e.IP.String()]; active {
				return fmt.Errorf("端点 %s 已停止，等待撤销运行时规则", e.Name)
			}
			continue
		}
		spaces[e.Container] = ns
		running = append(running, e)
		priority, priorityErr := gatewayPriority(c, e)
		a := c.NetworkSettings.Networks[e.Network()]
		if priorityErr != nil || a.IPAddress != e.IP.String() || a.GwPriority != priority || !slices.ContainsFunc(nets, func(n network) bool {
			return n.ID == a.NetworkID && h.owned(n, e) && len(n.Containers) == 1 && n.Containers[e.Container].IPv4Address == e.IP.String()+"/30"
		}) {
			return fmt.Errorf("端点 %s 专用网络已改变，请重试", e.Name)
		}
	}
	for _, r := range h.state.Routes {
		ns := spaces[r.Container]
		if r.Container != "" && ns == nil {
			return fmt.Errorf("端点的路由待清理")
		}
		rows, err := h.exec.routes(ctx, ns, "exact", r.Dest+"/32")
		if err != nil {
			return err
		}
		if len(rows) != 1 || !rows[0].owned(r) {
			return fmt.Errorf("路由 %s 需要恢复", r.Dest)
		}
	}
	digest, err := h.fw.digest(ctx)
	if err != nil {
		return err
	}
	if digest != h.state.FirewallHash {
		return fmt.Errorf("互联防火墙规则已改变，请重试")
	}
	nic, err := localInterface(h.state.Config.Internal)
	if err != nil {
		return err
	}
	live := liveConfig(h.state.Config, running)
	macs, err := h.exec.sourceMACs(ctx, live, nic)
	if err != nil {
		return err
	}
	for _, e := range live.Endpoints {
		if h.state.Sources[e.IP.String()] != macs[e.Ref] {
			return fmt.Errorf("端点 %s 的二层来源已改变，请重试", e.IP)
		}
	}

	return nil
}
