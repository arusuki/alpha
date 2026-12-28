package app

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"project-alpha/internal/bastion"
	"project-alpha/internal/buildinfo"
	"project-alpha/internal/cluster"
	"project-alpha/internal/containers"
	"project-alpha/internal/gpu"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/linkhost"
	"project-alpha/internal/mihomo"
	"project-alpha/internal/platform"
	"project-alpha/internal/process"
	"project-alpha/internal/registry"
	"project-alpha/internal/storage"
	"project-alpha/internal/updater"
	"project-alpha/internal/updates"

	web "project-alpha/dist"
)

type stringFlags []string

func (s *stringFlags) String() string { return fmt.Sprint([]string(*s)) }
func (s *stringFlags) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func Run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "container-permissions-helper":
			if len(args) != 1 {
				return fmt.Errorf("container-permissions-helper does not accept arguments")
			}
			return containers.ServePermissionsHelper(ctx, os.Stdin, os.Stdout)
		case "interconnect":
			return linkhost.Init(ctx, args[1:], os.Stdout, containers.CheckLinkRemoval)
		case "share-node":
			return bastion.InitializeCLI(ctx, args[1:], os.Stdout)
		case "bastion":
			return bastion.CLI(ctx, args[1:], os.Stdout)
		case "workspace-helper":
			return storage.WorkspaceHelper(ctx, args[1:], os.Stdout)
		case "process":
			return process.RunCLI(ctx, args[1:])
		case "containers":
			return containersCLI(ctx, args[1:])
		}
	}
	return serve(ctx, args)
}

type serviceConfig struct {
	mode, address, directory, token, password, tetragonSocket string
	hosts                                                     []string
	proxies                                                   httpapi.TrustedProxies
	secure, automaticToken                                    bool
}

func serve(ctx context.Context, args []string) error {
	serving := len(args) > 0 && args[0] == "serve"
	if serving {
		args = args[1:]
	}
	p := flag.NewFlagSet("project-alpha", flag.ContinueOnError)
	p.SetOutput(os.Stdout)
	p.Usage = func() {
		if !serving {
			printHelp(p.Output())
			return
		}
		fmt.Fprint(p.Output(), serveHelp)
		p.PrintDefaults()
	}
	directory := os.Getenv("PROJECT_ALPHA_DATA_DIR")
	if directory == "" {
		directory = "data"
	}
	p.StringVar(&directory, "data-dir", directory, "服务独占的数据目录。可用 PROJECT_ALPHA_DATA_DIR 设置默认值")
	host := p.String("host", "127.0.0.1", "监听地址")
	port := p.Int("port", 8765, "HTTP 端口")
	control := p.Bool("control", false, "启动总控网页和管理服务（默认）")
	worker := p.Bool("worker", false, "启动计算节点，只提供 API")
	registryMode := p.Bool("registry", false, "启动公网注册入口，由总控主动连接")
	registryTokenFile := p.String("registry-token-file", "", "registry 连接令牌文件。未指定时读 PROJECT_ALPHA_REGISTRY_TOKEN，缺省时自动生成并保存")
	regPassFile := p.String("reg-pass-file", "", "registry 入口密码文件，限 8 位 ASCII 字母或数字。未指定时读 REG_PASS")
	workerTokenFile := p.String("worker-token-file", "", "worker 连接令牌文件。未指定时读 PROJECT_ALPHA_WORKER_TOKEN，缺省时自动生成并保存")
	secure := p.Bool("secure-cookie", false, "为 HTTPS 启用 Secure 会话 Cookie")
	tetragonSocket := p.String("tetragon-socket", process.DefaultSocket, "容器进程监控使用的 Tetragon gRPC Unix socket")
	var hosts stringFlags
	var proxies httpapi.TrustedProxies
	p.Func("trusted-proxy", "可覆写 X-Forwarded-For 的直连代理 IP 或 CIDR，可重复指定。默认不信任代理头", proxies.Set)
	p.Var(&hosts, "allowed-host", "允许访问的其他主机名，可重复指定")
	if run, err := buildinfo.ParseFlags(p, args); !run {
		return err
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("invalid port")
	}
	if *control && *worker || *control && *registryMode || *worker && *registryMode {
		return fmt.Errorf("--control, --worker and --registry are mutually exclusive")
	}
	if !*registryMode && *regPassFile != "" {
		return fmt.Errorf("--reg-pass-file requires --registry")
	}
	if !*registryMode && *registryTokenFile != "" {
		return fmt.Errorf("--registry-token-file requires --registry; configure registry nodes in the control web interface")
	}

	cfg := serviceConfig{
		mode: "control", address: net.JoinHostPort(*host, strconv.Itoa(*port)), directory: directory,
		hosts: hosts, proxies: proxies, secure: *secure, tetragonSocket: *tetragonSocket,
	}
	if *worker {
		cfg.mode = "worker"
	}
	if !*worker && *workerTokenFile != "" {
		return fmt.Errorf("--worker-token-file requires --worker")
	}
	if *registryMode {
		cfg.mode = "registry"
	}
	if err := cfg.loadCredentials(*workerTokenFile, *registryTokenFile, *regPassFile); err != nil {
		return err
	}
	return cfg.run(ctx)
}

func (cfg *serviceConfig) loadCredentials(workerFile, registryFile, passwordFile string) error {
	if cfg.mode == "control" {
		return nil
	}
	file, env := workerFile, "PROJECT_ALPHA_WORKER_TOKEN"
	if cfg.mode == "registry" {
		file, env = registryFile, "PROJECT_ALPHA_REGISTRY_TOKEN"
	}
	token, err := readSecret(file, env)
	if err != nil {
		return fmt.Errorf("read %s token: %w", cfg.mode, err)
	}
	cfg.token = token
	cfg.automaticToken = file == "" && token == ""
	if !cfg.automaticToken && !cluster.ValidToken(token) {
		return fmt.Errorf("%s token from --%s-token-file or %s must contain 32–256 non-whitespace ASCII characters", cfg.mode, cfg.mode, env)
	}
	if cfg.mode == "registry" {
		cfg.password, err = readSecret(passwordFile, "REG_PASS")
		if err != nil {
			return err
		}
		if !registry.ValidPass(cfg.password) {
			return fmt.Errorf("REG_PASS must contain exactly 8 ASCII letters or digits")
		}
	}
	return nil
}

func openServiceDatabase(directory, mode string) (*platform.Database, error) {
	if err := updater.ServiceDatabase(mode).PrepareStartup(directory); err != nil {
		return nil, err
	}
	return platform.OpenDatabase(directory, func(tx *sql.Tx) error {
		switch mode {
		case "worker":
			return Initialize(tx)
		case "registry":
			return registry.Initialize(tx)
		case "control":
			return cluster.Initialize(tx)
		default:
			return fmt.Errorf("unknown service mode %q", mode)
		}
	})
}

func (cfg serviceConfig) run(ctx context.Context) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if _, err = os.Stat(filepath.Join(filepath.Dir(executable), ".alpha-update-pending")); !os.IsNotExist(err) {
		return fmt.Errorf("interrupted update: inspect .alpha-update-pending and restore consistent binaries/database before starting; existing data preserved")
	}
	db, err := openServiceDatabase(cfg.directory, cfg.mode)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	identity, err := db.CheckMode(cfg.mode)
	if err != nil {
		return err
	}

	if cfg.mode == "control" {
		control, err := cluster.NewControl(db)
		if err != nil {
			return err
		}
		defer control.Close()
		server := platform.NewServer(db, control, web.Assets, cfg.hosts, cfg.secure)
		server.ShareEntrance = control.ShareEntrance
		return cfg.listen(ctx, server, control.Updates)
	}
	lock, err := db.LockService()
	if err != nil {
		return err
	}
	defer lock.Close()
	updateManager, err := updates.New(db.Directory, cfg.mode, identity)
	if err != nil {
		return err
	}
	defer updateManager.Close()
	if cfg.mode == "worker" {
		return cfg.worker(ctx, db, identity, updateManager)
	}
	if cfg.automaticToken {
		cfg.token, err = ensureServiceToken(db.Directory, "registry")
		if err != nil {
			return fmt.Errorf("load registry token: %w", err)
		}
	}
	frontend := registry.NewServer(db, cfg.password, cfg.token, cfg.hosts, cfg.secure)
	frontend.Mihomo, err = mihomo.New(db)
	if err != nil {
		return err
	}
	defer frontend.Mihomo.Close()
	frontend.Hub.Updates = updateManager
	defer frontend.Hub.Close()

	return cfg.listen(ctx, frontend, updateManager)
}

func (cfg serviceConfig) worker(ctx context.Context, db *platform.Database, identity string, updateManager *updates.Manager) error {
	if cfg.automaticToken {
		var err error
		cfg.token, err = ensureServiceToken(db.Directory, "worker")
		if err != nil {
			return fmt.Errorf("load worker token: %w", err)
		}
	}
	proxy, err := mihomo.New(db)
	if err != nil {
		return err
	}
	defer proxy.Close()
	storageHandler := storage.NewHandler(db)
	defer storageHandler.Close()
	storageHandler.Start(ctx, updateManager.WorkspaceStatus)
	var watcher *process.Watcher
	if source, err := process.Dial(cfg.tetragonSocket); err != nil {
		log.Printf("未启用容器进程监控：%v", err)
	} else {
		watcher = process.NewWatcher(ctx, source)
		defer watcher.Close()
	}
	gpuMonitor := gpu.NewMonitor(ctx, db, containers.RootlessControlSocket)
	defer gpuMonitor.Close()
	node := &cluster.Worker{Mihomo: proxy, Updates: updateManager, ID: identity, Token: cfg.token, Inventory: func(ctx context.Context) (cluster.Inventory, error) {
		value, err := inventory(ctx, db)
		value.GPU = gpuMonitor.Summary()
		return value, err
	}}
	containerHandler := containers.NewHandler(db)
	linkCtx, stopLinks := context.WithCancel(ctx)
	linksDone := make(chan struct{})
	go func() {
		defer close(linksDone)
		containerHandler.WatchLinks(linkCtx)
	}()
	defer func() {
		stopLinks()
		<-linksDone
	}()
	recoverCtx, recoverCancel := context.WithTimeout(ctx, 30*time.Second)
	if err := containerHandler.ReconcileServices(recoverCtx); err != nil {
		log.Printf("节点服务挂载恢复未完成：%v", err)
	}
	recoverCancel()
	node.Services = containerHandler.ServiceStatuses
	node.Module = Modules{
		Storage: storageHandler, Containers: workerContainers{containerHandler, storageHandler},
		Process: process.NewHandler(watcher, func() (string, error) { return platform.ContainerEndpoint(db.SQL) }),
		GPU:     gpuMonitor,
	}

	return cfg.listen(ctx, node, updateManager)
}

func (cfg serviceConfig) listen(ctx context.Context, handler http.Handler, updateManager *updates.Manager) error {
	ctx, cancelService := context.WithCancel(ctx)
	defer cancelService()
	updateDone := make(chan struct{})
	defer close(updateDone)
	go func() {
		select {
		case <-updateManager.Requested:
			cancelService()
		case <-updateDone:
		}
	}()
	listener, err := net.Listen("tcp", cfg.address)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: cfg.proxies.Wrap(handler), BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 65536}
	done := make(chan struct{})
	defer close(done)
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				server.Close()
			}
		case <-done:
		}
	}()
	log.Printf("project alpha: http://%s (%s)", listener.Addr(), cfg.mode)

	if cfg.automaticToken {
		log.Printf("%s token file: %s", cfg.mode, filepath.Join(cfg.directory, cfg.mode+"-token"))
	}
	if err := updateManager.Automatic(); err != nil {
		log.Printf("%s 自动更新检查失败: %v", cfg.mode, err)
	}
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		if handoff := updateManager.Handoff(); handoff != nil {
			return handoff
		}
		return nil
	}
	return err
}
