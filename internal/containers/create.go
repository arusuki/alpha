package containers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"project-alpha/internal/platform"
)

var hostSSHPortPattern = regexp.MustCompile(`Port ([0-9]+)/`)

type CreateRequest struct {
	previous   *memberPlan
	MemberID   string `json:"-"`
	SSHKey     string `json:"-"`
	Name       string `json:"name"`
	Owner      string `json:"owner"`
	Image      string `json:"image"`
	Network    string `json:"network"`
	Port       int    `json:"port"`
	GPUs       string `json:"gpus"`
	LocalProxy bool   `json:"local_proxy"`
	Password   string `json:"password"`
}

func password(value string) (string, error) {
	if value == "" {
		return platform.RandomHex(12), nil
	}
	if len(value) < 8 || len(value) > 256 || strings.ContainsAny(value, "\x00\r\n:") {
		return "", fmt.Errorf("root 密码需为 8–256 字节，不能含换行、冒号或 NUL")
	}
	return value, nil
}

func validOwner(owner string) bool {
	return len(owner) > 0 && len(owner) <= 128 && !strings.ContainsAny(owner, "\x00\r\n")
}

func (req *CreateRequest) validate(cfg Config) error {
	if !validName.MatchString(req.Name) || req.Name == "data" {
		return fmt.Errorf("容器名需为 1–63 位字母、数字、下划线、点或连字符，以字母或数字开头，且不能为 data")
	}
	if req.Owner == "" {
		req.Owner = req.Name
	}
	if !validOwner(req.Owner) {
		return fmt.Errorf("所属用户需为 1–128 字节且不能含换行")
	}
	if req.Network == "" {
		req.Network = "bridge"
	}
	if req.Network != "host" && req.Network != "bridge" {
		return fmt.Errorf("网络模式仅支持 host / bridge")
	}
	if req.LocalProxy && req.Network != "bridge" {
		return fmt.Errorf("localhost 代理选项仅用于 bridge 模式")
	}
	if req.GPUs == "" {
		req.GPUs = "all"
	}
	g, e := strconv.Atoi(req.GPUs)
	if req.GPUs != "all" && (e != nil || g < 1 || g > 7) {
		return fmt.Errorf("GPU 数量必须是 all 或 1–7")
	}
	if req.Image == "" {
		req.Image = cfg.Image
	}
	cfg.Image = req.Image
	if req.Image == "" {
		return fmt.Errorf("请先配置默认镜像或填写本次镜像")
	}
	return cfg.validate()
}

type reservedPorts map[int]bool

func (req CreateRequest) managedPorts(records []Record, endpoint, daemon string) (reservedPorts, error) {
	used := reservedPorts{}
	for _, r := range records {
		if r.Endpoint == endpoint && r.Daemon == daemon {
			if r.Owner == req.Owner {
				return nil, fmt.Errorf("该使用者在此 node 已有容器 %s", r.Name)
			}
			if r.Name == req.Name {
				return nil, fmt.Errorf("名称 %s 已有管理记录，请处理原记录", req.Name)
			}
			used[r.Spec.Port] = true
		}
	}
	return used, nil
}

func (used reservedPorts) include(c inspection) {
	for _, bindings := range c.HostConfig.PortBindings {
		for _, b := range bindings {
			if p, e := strconv.Atoi(b.HostPort); e == nil {
				used[p] = true
			}
		}
	}
	// Reserve SSH ports encoded in host-network container commands.
	if c.HostConfig.NetworkMode == "host" {
		for _, match := range hostSSHPortPattern.FindAllStringSubmatch(strings.Join(c.Config.Cmd, " "), -1) {
			p, _ := strconv.Atoi(match[1])
			used[p] = true
		}
	}
}

func (used reservedPorts) choose(port, start int) (int, error) {
	if port < 0 || port > 65535 {
		return 0, fmt.Errorf("SSH 端口必须为 1–65535，或 0 自动分配")
	}
	candidate := port
	if candidate == 0 {
		candidate = start
	}
	// Docker performs the authoritative bind at start.
	for ; candidate <= 65535; candidate++ {
		if used[candidate] {
			if port != 0 {
				return 0, fmt.Errorf("SSH 端口 %d 已被容器配置占用", port)
			}
			continue
		}
		listener, err := net.Listen("tcp", ":"+strconv.Itoa(candidate))
		if err == nil {
			listener.Close()
			return candidate, nil
		}
		if port != 0 || !errors.Is(err, syscall.EADDRINUSE) {
			return 0, fmt.Errorf("SSH 端口 %d 不可用: %w", candidate, err)
		}
	}
	return 0, fmt.Errorf("没有可分配的 SSH 端口")
}

func validMemberDir(dir, marker, id string) bool {
	if directory(dir) != nil {
		return false
	}
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Size() != int64(len(id)) {
		return false
	}
	raw, err := os.ReadFile(marker)
	return err == nil && string(raw) == id
}

func (req CreateRequest) prepareData(db *platform.Database, cfg Config, daemon string) (string, error) {
	gate := "/run/project-alpha-" + platform.RandomHex(16) + ".ready"
	userDir := filepath.Join(cfg.BaseDir, req.Name)
	marker := filepath.Join(userDir, ".project-alpha-member")
	_, err := os.Lstat(userDir)
	reuse := err == nil
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if reuse {
		if req.MemberID == "" || !validMemberDir(userDir, marker, req.MemberID) {
			return "", fmt.Errorf("数据目录 %s 已存在且不属于本次分配，不覆盖", userDir)
		}
	}
	var previous string
	if p := req.previous; p != nil {
		if !reuse || daemon != p.Daemon || cfg.Endpoint != p.Endpoint || cfg.BaseDir != p.BaseDir {
			return "", fmt.Errorf("创建计划的目录或 Docker 身份已变更，拒绝重试")
		}
		gate, previous = p.Gate, p.raw
	}
	if err = os.MkdirAll(cfg.BaseDir, 0o755); err != nil {
		return "", err
	}
	if err = directory(cfg.BaseDir); err != nil {
		return "", err
	}
	if !reuse {
		if err = os.Mkdir(userDir, 0o755); err != nil {
			return "", err
		}
		if req.MemberID != "" {
			if err = os.WriteFile(marker, []byte(req.MemberID), 0o600); err != nil {
				return "", err
			}
		}
	}
	if err = directory(userDir); err != nil {
		return "", err
	}
	for _, path := range []string{filepath.Join(userDir, "workspace"), filepath.Join(userDir, "home"), filepath.Join(cfg.BaseDir, "data")} {
		if err = os.MkdirAll(path, 0o755); err != nil {
			return "", err
		}
		if err = directory(path); err != nil {
			return "", err
		}
	}
	if req.MemberID != "" {
		plan := memberPlan{Request: req, Endpoint: cfg.Endpoint, Daemon: daemon, Gate: gate, BaseDir: cfg.BaseDir}
		if err := saveMemberPlan(db, previous, plan); err != nil {
			return "", err
		}
	}
	return gate, nil
}

func (req CreateRequest) dockerArgs(cfg Config, gate string) []string {
	userDir := filepath.Join(cfg.BaseDir, req.Name)
	script := fmt.Sprintf("while [ ! -f %s ]; do sleep 1; done; /usr/sbin/sshd && touch %s.started && exec /bin/bash", gate, gate)
	args := []string{"create", "--pull", "never", "--name", req.Name, "--hostname", "docker-" + req.Name, "--network", req.Network, "--ipc", "host", "--restart", "unless-stopped", "--tty", "--interactive", "--ulimit", "memlock=-1:-1", "--gpus", "driver=nvidia,count=" + req.GPUs, "--user", "root", "--label", "project-alpha.owner=" + req.Owner, "--entrypoint", "/bin/bash"}
	if req.MemberID != "" {
		args = append(args, "--label", "project-alpha.member="+req.MemberID)
	}
	for _, dest := range []string{"workspace", "home", "data"} {
		source := filepath.Join(userDir, dest)
		if dest == "data" {
			source = filepath.Join(cfg.BaseDir, "data")
		}
		args = append(args, "--mount", "type=bind,src="+source+",dst=/"+dest)
	}
	if req.Network == "bridge" {
		args = append(args, "--publish", strconv.Itoa(req.Port)+":22")
	}
	if req.LocalProxy {
		args = append(args, "--env", "HTTP_PROXY=http://localhost:7890", "--env", "HTTPS_PROXY=http://localhost:7890")
	}
	args = append(args, req.Image, "-c", script)
	return args
}

func (h *containerLifecycle) availablePort(ctx context.Context, cfg Config, daemon string, req CreateRequest) (int, error) {
	records, err := platform.ManagedContainers(h.db.SQL)
	if err != nil {
		return 0, err
	}
	used, err := req.managedPorts(records, cfg.Endpoint, daemon)
	if err != nil {
		return 0, err
	}
	// Include stopped containers: their configured ports remain reserved here.
	ids, err := h.docker.run(ctx, cfg.Endpoint, []string{"ps", "-aq", "--no-trunc"}, "")
	if err != nil {
		return 0, err
	}
	for _, id := range strings.Fields(ids) {
		c, e := h.docker.inspect(ctx, cfg.Endpoint, id)
		if e != nil {
			return 0, e
		}
		owner, e := h.db.ContainerOwner(c.ID, inspectionOwner(c))
		if e != nil {
			return 0, e
		}
		if owner == req.Owner {
			return 0, fmt.Errorf("该使用者在此 node 已有容器 %s，请选择领养", strings.TrimPrefix(c.Name, "/"))
		}
		if strings.TrimPrefix(c.Name, "/") == req.Name {
			return 0, fmt.Errorf("容器 %s 已存在，请选择领养或使用其他名称", req.Name)
		}
		used.include(c)
	}
	return used.choose(req.Port, cfg.StartPort)
}

func (h *containerLifecycle) create(ctx context.Context, cfg Config, req CreateRequest, actor string) (map[string]any, error) {
	if err := req.validate(cfg); err != nil {
		return nil, err
	}
	if err := h.db.Transaction(func(tx *sql.Tx) error {
		if err := platform.CheckContainerEndpoint(tx, cfg.Endpoint); err != nil {
			return err
		}
		return platform.CheckContainerOwner(tx, "", req.Owner)
	}); err != nil {
		return nil, err
	}
	pass, err := password(req.Password)
	if err != nil {
		return nil, err
	}
	daemon, err := h.docker.daemon(ctx, cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	port, err := h.availablePort(ctx, cfg, daemon, req)
	if err != nil {
		return nil, err
	}
	req.Port = port
	if _, err = h.docker.run(ctx, cfg.Endpoint, []string{"image", "inspect", req.Image}, ""); err != nil {
		return nil, fmt.Errorf("镜像不可用，请先在本机准备镜像: %w", err)
	}
	gate, err := req.prepareData(h.db, cfg, daemon)
	if err != nil {
		return nil, err
	}
	args := req.dockerArgs(cfg, gate)
	out, err := h.docker.run(ctx, cfg.Endpoint, args, "")
	if err != nil {
		return nil, fmt.Errorf("创建失败；数据目录已保留，请核对容器和目录后重试: %w", err)
	}
	id := strings.TrimSpace(out)
	if !fullID.MatchString(id) {
		return nil, fmt.Errorf("Docker create 未返回完整 ID；请刷新并检查 %s 的实际状态", req.Name)
	}
	c, err := h.docker.inspect(ctx, cfg.Endpoint, id)
	if err != nil {
		return nil, h.docker.rollbackCreated(cfg.Endpoint, id, err)
	}
	r := Record{ID: id, Endpoint: cfg.Endpoint, Daemon: daemon, Name: req.Name, Owner: req.Owner, Spec: Spec{Image: req.Image, Network: req.Network, Port: port, GPUs: req.GPUs, LocalProxy: req.LocalProxy, BaseDir: cfg.BaseDir}, Fingerprint: c.Fingerprint(), Origin: "create", Gate: gate}
	if err = saveManaged(h.db, r, actor, req.MemberID); err != nil {
		return nil, h.docker.rollbackCreated(cfg.Endpoint, id, err)
	}
	if _, err = h.docker.run(ctx, cfg.Endpoint, []string{"start", id}, ""); err != nil {
		return nil, fmt.Errorf("容器 %s 已登记但启动失败；可重试初始化: %w", req.Name, err)
	}
	if req.MemberID != "" {
		if err = h.installMemberKey(ctx, r, req.MemberID, req.SSHKey); err != nil {
			return nil, err
		}
	}
	if err = h.initialize(ctx, r, pass, actor); err != nil {
		return nil, fmt.Errorf("容器 %s 已登记，SSH 尚未启用；请重试初始化: %w", req.Name, err)
	}
	return map[string]any{"id": id, "name": req.Name, "port": port, "password": pass}, nil
}

func (h *containerLifecycle) initialize(ctx context.Context, r Record, pass, actor string) error {
	port := 22
	if r.Spec.Network == "host" {
		port = r.Spec.Port
	}
	// Persist the SSH port in the new container's config so ordinary sshd -T
	// reports the same effective port during subsequent adoption checks.
	setup := fmt.Sprintf("command -v chpasswd && mkdir -p /run/sshd && sed -i '/^[[:space:]]*Port[[:space:]]/d' /etc/ssh/sshd_config && sed -i '1iPort %d\\nPermitRootLogin yes\\nPasswordAuthentication yes' /etc/ssh/sshd_config && /usr/sbin/sshd -t", port)
	_, err := h.docker.run(ctx, r.Endpoint, []string{"exec", r.ID, "/bin/sh", "-c", setup}, "")
	if err != nil {
		return fmt.Errorf("镜像的 chpasswd、sed 或 SSH 配置检查失败: %w", err)
	}
	out, err := h.docker.run(ctx, r.Endpoint, []string{"exec", r.ID, "/usr/sbin/sshd", "-T"}, "")
	if err != nil {
		return fmt.Errorf("读取新容器 SSH 配置失败: %w", err)
	}
	ports := sshPorts(out)
	if len(ports) != 1 || ports[0] != port {
		return fmt.Errorf("新容器 SSH 端口应为 %d，实际为 %v；请检查镜像中 SSH Include 配置", port, ports)
	}
	_, err = h.docker.run(ctx, r.Endpoint, []string{"exec", "-i", r.ID, "/bin/sh", "-c", `set -e; chpasswd; touch "$1"; i=0; while [ ! -f "$1.started" ] && [ "$i" -lt 10 ]; do sleep 1; i=$((i+1)); done; test -f "$1.started"`, "sh", r.Gate}, "root:"+pass+"\n")
	if err != nil {
		return fmt.Errorf("密码设置或 SSH 启动失败，请检查容器运行状态后重试初始化: %w", err)
	}

	return h.db.Transaction(func(tx *sql.Tx) error {
		return platform.InitializeContainer(tx, r, actor)
	})
}

// Only the newly created, still unregistered container is eligible for rollback.
// Docker rm has neither --force nor --volumes; all bind data remains intact.
func (h dockerClient) rollbackCreated(endpoint, id string, cause error) error {
	_, err := h.run(context.Background(), endpoint, []string{"rm", id}, "")
	if err != nil {
		return fmt.Errorf("登记失败: %v；新容器 %s 清理也失败: %v。请手动核对，数据目录已保留", cause, id, err)
	}
	return fmt.Errorf("登记失败: %v；本次新建容器已撤销，数据目录已保留，请核对目录后再创建", cause)
}
