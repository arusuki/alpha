package rootless

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"project-alpha/internal/containerorigin"

	"golang.org/x/sys/unix"
)

const controlPath = containerorigin.ControlPath

type controlRequest struct {
	Args    []string `json:"args"`
	Service string   `json:"service,omitempty"`
}
type controlResponse struct {
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}
type daemon struct {
	journal  *mountJournal
	ctx      context.Context
	audit    *creationAudit
	watchers map[string]*eventWatcher
	wg       sync.WaitGroup
	requests chan controlJob
	events   chan bindingEvent
	current  atomic.Pointer[bindingStore]
}

type controlJob struct {
	ctx     context.Context
	options options
	reply   chan controlResponse
}

func newDaemon(ctx context.Context, journal *mountJournal) *daemon {
	d := &daemon{ctx: ctx, journal: journal, requests: make(chan controlJob), events: make(chan bindingEvent)}
	d.publish()
	return d
}

// Receipts are replaced as a whole, so a shallow copy freezes every binding.
func (d *daemon) publish() {
	old := d.current.Load()
	if old != nil && slices.Equal(old.Bindings, d.journal.store.Bindings) {
		return
	}
	d.current.Store(&bindingStore{Version: d.journal.store.Version, Bindings: slices.Clone(d.journal.store.Bindings)})
}

// Only this goroutine changes mounts and event subscriptions. A slow client
// or a pending Docker call never holds up reads of the published journal.
func (d *daemon) start() {
	d.wg.Go(func() {
		d.syncWatchers()
		for d.ctx.Err() == nil {
			select {
			case <-d.ctx.Done():
				return
			case job := <-d.requests:
				if job.ctx.Err() != nil || d.ctx.Err() != nil {
					continue
				}
				var output bytes.Buffer
				err := d.journal.executeWrite(job.options, &output)
				d.syncWatchers()
				d.publish()
				job.reply <- responseFor(&output, err)
			case event := <-d.events:
				if d.ctx.Err() != nil {
					return
				}
				if err := d.recoverEvent(event); err != nil {
					fmt.Fprintln(os.Stderr, "事件恢复挂载：", err)
				}
				d.publish()
			}
		}
	})
}

func lockDaemon(directory, name string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(directory, "daemon.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("已有 %s 运行", name)
		}
		return nil, err
	}
	return lock, nil
}

func runDaemon(o options) (retErr error) {
	if filepath.Clean(o.ControlSocket) != runtimeDirectory+"/control.sock" {
		return errors.New("daemon 管理 socket 固定为 /run/rootless-docker/control.sock；客户端可通过挂载目录使用其他路径")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := rootDirectory(runtimeDirectory, 0o755); err != nil {
		return err
	}
	if err := rootDirectory(stateDirectory, 0o700); err != nil {
		return err
	}
	lock, err := lockDaemon(runtimeDirectory, "rootless 管理 daemon")
	if err != nil {
		return err
	}
	defer lock.Close()
	store, err := loadBindings(stateDirectory + "/bindings.json")
	if err != nil {
		return err
	}
	boot, err := hostBootID()
	if err != nil {
		return err
	}
	if err = installSupervisor(); err != nil {
		return err
	}
	m := newServiceManager(ctx, serviceRootless)
	if err = m.initialize(o); err != nil {
		return err
	}
	u, err := lookupAccount()
	if err != nil {
		return err
	}
	lease, err := startLeaseServer(runtimeDirectory+"/lease.sock", u.UID)
	if err != nil {
		return err
	}
	origins := originStore{directory: stateDirectory + "/origins"}
	if err = rootDirectory(origins.directory, 0o700); err != nil {
		lease.Close()
		return err
	}
	audit := &creationAudit{store: origins, bootID: boot, procRoot: "/proc"}
	d := newDaemon(ctx, &mountJournal{manager: m, user: u, store: store, bootID: boot, stateFile: stateDirectory + "/bindings.json", sourceSocket: auditSocket})
	d.audit = audit
	d.journal.savedBindings, err = jsonBytes(store)
	if err != nil {
		lease.Close()
		return err
	}
	// Register cleanup before starting: partially successful startup must not
	// leave a detached dockerd behind. Independent cleanup also covers errors.
	defer func() {
		cancel()
		d.wg.Wait()
		m.ctx = context.Background()
		if e := d.journal.detachAll(); e != nil {
			retErr = errors.Join(retErr, fmt.Errorf("清理挂载：%w", e))
		}
		lease.Close()
		if _, e := m.systemctl(u, "stop", serviceName); e != nil {
			retErr = errors.Join(retErr, fmt.Errorf("停止 dockerd：%w", e))
		}
	}()
	if _, err = m.systemctl(u, "start", serviceName); err != nil {
		return err
	}
	if err = m.verifyDaemon(u); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return d.serveRootless(o, cancel)
}

func listenDaemonSocket(path string, uid, gid int) (*net.UnixListener, error) {
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chown(path, uid, gid); err == nil {
		err = os.Chmod(path, 0o660)
	}
	if err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func (d *daemon) serveRootless(o options, cancel context.CancelFunc) (retErr error) {
	listener, err := listenDaemonSocket(o.ControlSocket, 0, o.SocketGID)
	if err != nil {
		return err
	}
	defer listener.Close()
	business, err := listenDaemonSocket(d.journal.sourceSocket, int(d.journal.user.UID), int(d.journal.user.GID))
	if err != nil {
		return err
	}
	defer business.Close()
	ctx, audit, u := d.ctx, d.audit, d.journal.user
	server := &http.Server{Handler: d.handler(), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, ConnContext: audit.connectionContext}
	businessServer := &http.Server{Handler: audit.proxy(layout(u).Socket), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }, ConnContext: audit.connectionContext}
	defer businessServer.Close()
	errCh := make(chan error, 2)
	go func() { errCh <- server.Serve(listener) }()
	go func() { errCh <- businessServer.Serve(business) }()
	d.start()
	fmt.Fprintf(os.Stdout, "rootless 管理服务已就绪：%s\nDockerd：%s\n", o.ControlSocket, layout(u).Socket)
	select {
	case <-ctx.Done():
	case err = <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			retErr = err
		}
	}
	cancel()
	// Close active HTTP requests and streaming logs; serialize against any
	// current mutation before stopping the host service.
	_ = server.Close()
	_ = businessServer.Close()
	return retErr
}

func unixTransport(socket string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, DisableCompression: true}
}

func (d *daemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(controlPath, d.control)
	mux.HandleFunc("/_rootless/logs", d.logs)
	mux.HandleFunc(containerorigin.Endpoint, d.audit.store.serveHTTP)
	mux.Handle("/", d.audit.proxy(layout(d.journal.user).Socket))
	return mux
}

func (d *daemon) control(w http.ResponseWriter, r *http.Request) {
	var result controlResponse
	var err error
	switch r.Method {
	case http.MethodGet:
		command, e := d.readCommand(r)
		if e != nil {
			http.Error(w, e.Error(), http.StatusBadRequest)
			return
		}
		result, err = d.read(r.Context(), command)
	case http.MethodPost:
		o, e := d.writeCommand(w, r)
		if e != nil {
			http.Error(w, e.Error(), http.StatusBadRequest)
			return
		}
		result, err = d.submit(r.Context(), o)
	default:
		http.Error(w, "需要 GET 或 POST", http.StatusMethodNotAllowed)
		return
	}
	if err != nil {
		http.Error(w, "管理服务正在停止或请求已取消", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (d *daemon) checkService(service string) error {
	if service != "" && service != string(d.journal.manager.service) {
		return errors.New("管理 socket 对应的服务不匹配，请检查节点服务配置")
	}
	return nil
}

func (d *daemon) readCommand(r *http.Request) (string, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || r.ContentLength != 0 {
		return "", errors.New("查询格式无效")
	}
	for k, values := range query {
		if (k != "command" && k != "service") || len(values) != 1 || values[0] == "" {
			return "", errors.New("查询参数无效")
		}
	}
	if err := d.checkService(query.Get("service")); err != nil {
		return "", err
	}
	command := query.Get("command")
	if !containerorigin.IsControlRead(command) {
		return "", fmt.Errorf("未知命令：%s", command)
	}
	return command, nil
}

func (d *daemon) writeCommand(w http.ResponseWriter, r *http.Request) (options, error) {
	var request controlRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if r.URL.RawQuery != "" || decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
		return options{}, errors.New("请求格式无效")
	}
	if err := d.checkService(request.Service); err != nil {
		return options{}, err
	}
	o, err := parseOptions(request.Args)
	if err != nil {
		return o, err
	}
	if d.journal.manager.service == serviceDRAM && o.Command != "add" && o.Command != "remove" {
		return o, errors.New("DRAM 管理接口只支持挂载、撤销、查询与状态")
	}
	if o.Help {
		return o, errors.New("请在客户端查看 --help")
	}
	switch o.Command {
	case "add", "remove", "proxy", "restart":
	case "test":
		if len(o.Args) == 0 || o.Args[0] == "exec" {
			return o, errors.New("交互命令必须在客户端执行")
		}
	default:
		return o, errors.New("该命令不允许通过管理 API 执行")
	}
	return o, nil
}

func (d *daemon) submit(ctx context.Context, o options) (controlResponse, error) {
	if err := d.ctx.Err(); err != nil {
		return controlResponse{}, err
	}
	if err := ctx.Err(); err != nil {
		return controlResponse{}, err
	}
	job := controlJob{ctx: ctx, options: o, reply: make(chan controlResponse, 1)}
	select {
	case d.requests <- job:
	case <-ctx.Done():
		return controlResponse{}, ctx.Err()
	case <-d.ctx.Done():
		return controlResponse{}, d.ctx.Err()
	}
	select {
	case result := <-job.reply:
		return result, nil
	case <-ctx.Done():
		return controlResponse{}, ctx.Err()
	case <-d.ctx.Done():
		return controlResponse{}, d.ctx.Err()
	}
}

func responseFor(output *bytes.Buffer, err error) controlResponse {
	response := controlResponse{Output: output.String()}
	if err != nil {
		response.Error = err.Error()
	}
	return response
}

// Readers take a private manager and the last fully published journal.
func (d *daemon) read(ctx context.Context, command string) (controlResponse, error) {
	if err := d.ctx.Err(); err != nil {
		return controlResponse{}, err
	}
	if err := ctx.Err(); err != nil {
		return controlResponse{}, err
	}
	j := d.journal
	reader := mountJournal{
		manager: newServiceManager(ctx, j.manager.service), user: j.user, bootID: j.bootID,
		store: *d.current.Load(), sourceSocket: j.sourceSocket,
	}
	var output bytes.Buffer
	err := reader.executeRead(command, &output)
	return responseFor(&output, err), nil
}

func (d *mountJournal) executeRead(command string, out io.Writer) error {
	switch command {
	case "list":
		return json.NewEncoder(out).Encode(d.store.Bindings)
	case "bindings":
		return json.NewEncoder(out).Encode(d.bindingStatuses())
	case "status":
		if err := d.verifySource(); err != nil {
			return err
		}
		if d.manager.service == serviceDRAM {
			fmt.Fprintf(out, "DRAM 采集 socket 已验证：%s\n关联：%d\n", d.sourceSocket, len(d.store.Bindings))
		} else {
			fmt.Fprintf(out, "管理服务运行中；rootless dockerd 已验证。\n数据：%s\n关联：%d\n", layout(d.user).Data, len(d.store.Bindings))
		}
		return nil
	default:
		return errors.New("未知查询命令")
	}
}

func (d *mountJournal) executeWrite(o options, out io.Writer) error {
	switch o.Command {
	case "add":
		return d.add(o, out)
	case "remove":
		return d.remove(o, out)
	case "proxy":
		if err := d.manager.configureProxy(d.user, o, out); err != nil {
			return err
		}
		if len(o.Proxies) > 0 || o.Clear || o.AllowLoopback != nil {
			return d.reconcile("", "")
		}
		return nil
	case "restart":
		if _, err := d.manager.systemctl(d.user, "restart", serviceName); err != nil {
			return err
		}
		if err := d.verifySource(); err != nil {
			return err
		}
		if err := d.reconcile("", ""); err != nil {
			return err
		}
		fmt.Fprintln(out, "rootless dockerd 已重启并恢复挂载。")
		return nil
	case "test":
		return d.testContainer(o.Args, out)
	default:
		return errors.New("未知写入命令")
	}
}

func (d *daemon) logs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "需要 GET", 405)
		return
	}
	cmd := exec.CommandContext(r.Context(), "tail", "-n", "100", "-F", layout(d.journal.user).Log+"/dockerd.log")
	out, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err = cmd.Start(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(200)
	_ = http.NewResponseController(w).Flush()
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		if _, err = fmt.Fprintln(w, scanner.Text()); err != nil {
			return
		}
		if err = http.NewResponseController(w).Flush(); err != nil {
			return
		}
	}
}

func clientRequest(o options, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if len(args) == 1 && containerorigin.IsControlRead(args[0]) {
		return containerorigin.ReadControl(ctx, o.ControlSocket, "", args[0])
	}
	return containerorigin.RunControl(ctx, o.ControlSocket, "", args)
}

func clientDockerEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_TLS", "DOCKER_CERT_PATH", "DOCKER_API_VERSION":
			continue
		}
		env = append(env, entry)
	}
	return env
}

func runClient(o options, args []string) error {
	if o.Command == "docker" {
		return execCommand(append([]string{"docker", "--host", "unix://" + o.ControlSocket}, o.Args...), clientDockerEnv())
	}
	if o.Command == "logs" {
		transport := unixTransport(o.ControlSocket)
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport}
		r, err := client.Get("http://rootless/_rootless/logs")
		if err != nil {
			return err
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return fmt.Errorf("日志请求失败：%s", r.Status)
		}
		_, err = io.Copy(os.Stdout, r.Body)
		return err
	}
	if o.Command == "test" && o.Args[0] == "exec" {
		name := "rootless-cli-test"
		if len(o.Args) == 2 {
			name = o.Args[1]
		}
		out, err := clientRequest(o, []string{"test", "up", name})
		fmt.Print(out)
		if err != nil {
			return err
		}
		cmd := []string{"docker", "--host", testHost, "exec", "-i"}
		if _, e := unix.IoctlGetTermios(0, unix.TCGETS); e == nil {
			cmd = append(cmd, "-t")
		}
		cmd = append(cmd, "--user", "0", name, "/bin/sh")
		return execCommand(cmd, clientDockerEnv())
	}
	out, err := clientRequest(o, args)
	fmt.Print(out)
	return err
}
