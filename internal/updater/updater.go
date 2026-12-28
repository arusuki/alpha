// Package updater implements the pre-1.0, local, offline-service update tool.
package updater

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/platform"

	link "project-alpha/internal/interconnect"
)

type options struct {
	role, directory, binDir, repo, proxy, tag string
	check, prerelease, databaseOnly           bool
	servicesOnly                              bool
	published                                 bool
	prepare                                   func(*PreparedUpdate) error
	prepared                                  *PreparedUpdate
	bootstrap                                 bool
	servicePlan, downloaded                   string
	command                                   string
	docker                                    dockerCommand
}
type binary struct{ source, destination string }

func releaseFiles(role string) []binary {
	files := binaries(role)
	if role == "worker" {
		files = append(files, binary{"dram-bwd", ""}, binary{serviceManifest, ""})
	}
	return files
}

func binaries(role string) []binary {
	result := []binary{{"project-alpha", "project-alpha"}}
	if role == "share-node" {
		result[0].destination = "project-alpha-jump"
	}
	if role == "worker" {
		result = append(result, binary{"rootless-docker", "rootless-docker"}, binary{"alpha-interconnect-helper", "alpha-interconnect-helper"})
	}
	return append(result, binary{"alpha-updater", "alpha-updater"})
}

func Run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "--bootstrap-protocol" {
		fmt.Fprintln(out, "1")
		return nil
	}
	if len(args) == 2 && args[0] == "_release" {
		return runRelease(ctx, args[1], out)
	}
	if len(args) == 2 && args[0] == "_release-service" {
		return serviceInstall(ctx, args[1], out, true)
	}
	if len(args) == 1 && args[0] == "--service-protocol" {
		fmt.Fprintln(out, ServiceProtocol)
		return nil
	}
	if len(args) == 2 && args[0] == "_prepare" {
		return prepareService(ctx, args[1], out)
	}
	if len(args) == 2 && args[0] == "_service" {
		return service(ctx, args[1], out)
	}
	// Private protocol used only by a verified release with the service lock
	// inherited on fd 3. Validate release containers before committing the
	// database; the installer owns container deployment and rollback.
	if len(args) > 0 && args[0] == "_migrate" {
		if len(args) != 3 {
			return fmt.Errorf("invalid migration arguments")
		}
		lock := os.NewFile(3, "service.lock")
		if lock == nil {
			return fmt.Errorf("missing inherited service lock")
		}
		defer lock.Close()
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		return migrateRelease(ctx, args[1], args[2], filepath.Dir(executable), lock, runDocker, out)
	}
	return runCLI(ctx, args, out)
}

func runCLI(ctx context.Context, args []string, out io.Writer) error {
	p := flag.NewFlagSet("alpha-updater", flag.ContinueOnError)
	p.SetOutput(out)
	var o options
	p.StringVar(&o.role, "role", "auto", "auto（从数据库读取）、control、worker、registry 或 share-node")
	p.StringVar(&o.directory, "data-dir", os.Getenv("PROJECT_ALPHA_DATA_DIR"), "已有数据目录，默认 data。share-node 不接受此选项")
	p.StringVar(&o.binDir, "bin-dir", "", "程序安装目录，默认取更新器所在目录。share-node 默认 /usr/local/libexec")
	p.StringVar(&o.repo, "repo", "arusuki/alpha", "GitHub owner/repo")
	p.StringVar(&o.proxy, "http-proxy", "", "下载代理地址，留空使用环境变量")
	p.StringVar(&o.tag, "tag", "", "指定已发布的 Git tag")
	p.BoolVar(&o.check, "check", false, "仅查看版本和计划，可在服务运行时执行")
	p.BoolVar(&o.prerelease, "prerelease", false, "纳入预发布版本，按发布时间选择")
	p.BoolVar(&o.databaseOnly, "database-only", false, "离线备份并原地升级数据库，不更新二进制")
	p.BoolVar(&o.servicesOnly, "services-only", false, "只同步 worker 已部署的服务容器，目标 tag 必须与主程序版本一致")
	p.Usage = func() {
		fmt.Fprintf(out, `用法：
  alpha-updater --data-dir DIR --bin-dir DIR [--role ROLE] [--check]
  alpha-updater --role share-node [--check]
  alpha-updater --database-only --data-dir DIR

先用 --check 查看计划。安装或迁移前停止共用目录的服务。
运行账号须能写入数据和程序目录。更新器不调用 sudo。
同步 worker 节点服务容器需要 Docker socket 权限和 Compose v2。
GitHub 认证读取 GH_TOKEN 或 GITHUB_TOKEN。

目标数据库版本：%d。升级范围由构建时的 Git tag 决定。

选项：
`, platform.DatabaseVersion)
		p.PrintDefaults()
	}
	if run, err := buildinfo.ParseFlags(p, args); !run {
		return err
	}
	if err := o.resolveCLI(); err != nil {
		return err
	}
	return reportCLI(o, out, func(writer io.Writer) error { return runConfigured(ctx, o, writer) })
}

func (o *options) resolveCLI() error {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return fmt.Errorf("only Linux amd64/arm64 release packages are supported")
	}
	if !repoPattern.MatchString(o.repo) {
		return fmt.Errorf("--repo must be owner/repo")
	}
	switch o.role {
	case "auto", "control", "worker", "registry", "share-node":
	default:
		return fmt.Errorf("unknown role %q", o.role)
	}
	if o.databaseOnly && (o.check || o.role == "share-node") {
		return fmt.Errorf("--database-only cannot be combined with --check or share-node")
	}
	if o.servicesOnly && o.databaseOnly {
		return fmt.Errorf("--services-only cannot be combined with --database-only")
	}
	if o.role == "share-node" && o.directory != "" {
		return fmt.Errorf("share-node has no platform database; omit --data-dir and PROJECT_ALPHA_DATA_DIR")
	}
	if o.directory == "" {
		o.directory = "data"
	}
	var err error
	o.command, err = os.Executable()
	if err != nil {
		return err
	}
	o.directory, err = filepath.Abs(o.directory)
	if err != nil {
		return err
	}
	if o.binDir == "" {
		if o.role == "share-node" {
			o.binDir = "/usr/local/libexec"
		} else {
			o.binDir = filepath.Dir(o.command)
		}
	}
	o.binDir, err = filepath.Abs(o.binDir)
	return err
}

func runConfigured(ctx context.Context, o options, out io.Writer) error {
	if o.prepared != nil {
		return run(ctx, o, github{}, out)
	}
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if o.proxy != "" {
		u, e := url.Parse(o.proxy)
		if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("invalid --http-proxy")
		}
		transport.Proxy = http.ProxyURL(u)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing non-HTTPS redirect")
		}
		if req.URL.Host != via[0].URL.Host {
			req.Header.Del("Authorization")
		}
		return nil
	}}
	o.bootstrap = !o.check && !o.databaseOnly
	return run(ctx, o, github{client, "https://api.github.com", o.repo, token}, out)
}

type updateRun struct {
	opts             options
	role             string
	servicesOnly     bool
	db               *platform.Database
	lock, binLock    *os.File
	schema           int
	installed, stage string
	release          Release
	files            []binary
	configured       *configuredUpdater
	containers       *containerPlan
}

func (u *updateRun) effectiveOptions() options {
	o := u.opts
	o.role = u.role
	o.servicesOnly = u.servicesOnly
	return o
}

func (u *updateRun) close() {
	if u.stage != "" {
		os.RemoveAll(u.stage)
	}
	if u.binLock != nil {
		u.binLock.Close()
	}
	if u.lock != nil {
		u.lock.Close()
	}
	if u.db != nil {
		u.db.SQL.Close()
	}
}

func (u *updateRun) openDatabase() error {
	if u.role == "share-node" {
		return nil
	}
	readOnly := u.opts.check || u.opts.prepare != nil || u.opts.bootstrap
	var err error
	u.db, err = platform.OpenExistingDatabase(u.opts.directory, readOnly)
	if err != nil {
		return fmt.Errorf("open existing database: %w", err)
	}
	if !readOnly {
		u.lock, err = u.db.LockService()
		if err != nil {
			return fmt.Errorf("stop the service before updating: %w", err)
		}
	}
	var role string
	if u.opts.bootstrap {
		u.schema, role, err = u.db.DatabaseIdentity()
	} else {
		u.schema, role, err = u.db.DatabaseState()
	}
	if err != nil {
		return err
	}
	if u.role == "auto" {
		u.role = role
	}
	if role != u.role {
		return fmt.Errorf("data directory belongs to %s, not %s", role, u.role)
	}
	if !u.opts.bootstrap {
		id, err := u.db.CheckMode(role)
		if err != nil {
			return err
		}
		return checkUpdateSettings(u.db.Directory, role, id)
	}
	return nil
}

func (u *updateRun) migrateOnly(out io.Writer) error {
	if u.schema == platform.DatabaseVersion {
		fmt.Fprintf(out, "数据库已是版本 %d\n", u.schema)
		return nil
	}
	if _, err := backupDatabase(u.db, out); err != nil {
		return err
	}
	if err := ServiceDatabase(u.role).Upgrade(u.opts.directory, u.lock, nil); err != nil {
		return err
	}
	fmt.Fprintf(out, "数据库已原地升级：%d → %d\n", u.schema, platform.DatabaseVersion)
	return nil
}

func (u *updateRun) checkInstallation(ctx context.Context) error {
	o := u.effectiveOptions()
	if o.role == "worker" {
		dir, e := filepath.EvalSymlinks(o.binDir)
		if e == nil && dir == filepath.Dir(link.Helper) {
			return fmt.Errorf("互联 helper 的 root 安装目录只由 interconnect init 更新")
		}
	}
	if o.servicesOnly && o.role != "worker" {
		return fmt.Errorf("--services-only requires the worker role")
	}
	// Serialize installations even when roles use distinct data directories.
	if !o.check && !o.bootstrap {
		f, err := os.OpenFile(filepath.Join(o.binDir, ".alpha-updater.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		u.binLock = f
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return fmt.Errorf("another updater is using this binary directory: %w", err)
		}
	}
	pending := filepath.Join(o.binDir, ".alpha-update-pending")
	if b, err := os.ReadFile(pending); err == nil {
		return fmt.Errorf("interrupted update: inspect %s and restore the saved binaries/database before retrying:\n%s", pending, b)
	} else if !os.IsNotExist(err) {
		return err
	}
	u.files = binaries(o.role)
	var err error
	u.installed, err = executableVersion(ctx, filepath.Join(o.binDir, u.files[0].destination), "project-alpha")
	return err
}

func (u *updateRun) selectRelease(ctx context.Context, g github) error {
	o := u.effectiveOptions()
	var err error
	var r Release
	if o.prepared != nil {
		if err := o.prepared.validate(o.binDir); err != nil {
			return err
		}
		u.stage = o.prepared.Stage
		if u.installed != o.prepared.Installed || u.schema != o.prepared.Schema {
			return fmt.Errorf("installed version or database changed after preparation; prepare the update again")
		}
		r.Tag = o.prepared.Tag
	} else if o.downloaded != "" {
		r.Tag = o.tag
	} else if o.tag != "" {
		if _, err = supportedVersion(o.tag); err != nil {
			return err
		}
		if o.published && g.token == "" {
			r = g.publicRelease(o.tag, runtime.GOARCH)
		} else {
			r, err = g.byTag(ctx, o.tag, o.prerelease)
		}
	} else {
		r, err = g.latest(ctx, o.prerelease)
	}
	u.release = r
	return err
}

func (u *updateRun) plan(ctx context.Context, g github, out io.Writer) (bool, error) {
	if err := u.checkInstallation(ctx); err != nil {
		return false, err
	}
	installed := u.installed
	old, err := supportedVersion(installed)
	if err != nil {
		return false, err
	}
	if err := u.selectRelease(ctx, g); err != nil {
		return false, err
	}
	r := u.release
	next, err := supportedVersion(r.Tag)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(out, "角色：%s；本地：%s；GitHub：%s；数据库：%d\n", u.role, installed, r.Tag, u.schema)
	if next.compare(old) < 0 {
		return false, fmt.Errorf("refusing downgrade from %s to %s", installed, r.Tag)
	}
	if u.servicesOnly && next.compare(old) != 0 {
		return false, fmt.Errorf("--services-only requires the installed version; use --tag %s", installed)
	}
	if next.compare(old) == 0 && !u.servicesOnly {
		if u.role != "worker" {
			// Even a no-op must let the target validate its database window.
			if !u.opts.bootstrap {
				fmt.Fprintln(out, "已是最新版本。仅升级数据库用 --database-only。")
				return false, nil
			}
		} else {
			u.servicesOnly = true
			fmt.Fprintln(out, "主程序已是最新版本，继续检查并同步服务容器。")
		}
	}
	if u.servicesOnly {
		u.files = nil
	}
	for _, f := range u.files {
		fmt.Fprintf(out, "更新：%s\n", filepath.Join(u.opts.binDir, f.destination))
	}
	if u.role == "worker" {
		fmt.Fprintf(out, "准备节点运维镜像 %s，更新已部署的 Tetragon、DRAM、Rootless Docker，保留部署参数和启停状态。\n", platform.WorkspaceImage())
	}
	return !u.opts.check, nil
}

func (u *updateRun) stageRelease(ctx context.Context, g github) error {
	o, r := u.effectiveOptions(), u.release
	var err error
	if o.prepared != nil {
		if err := o.prepared.verify(append(releaseFiles(o.role), binary{source: "release.tar.gz"})); err != nil {
			return err
		}
	} else {
		u.stage = o.downloaded
		if u.stage == "" {
			u.stage, err = os.MkdirTemp(o.binDir, ".alpha-stage-")
			if err != nil {
				return err
			}
		}
		payload := releaseFiles(o.role)
		names := make([]string, len(payload))
		for i, f := range payload {
			names[i] = f.source
		}
		if o.downloaded == "" {
			if err = g.download(ctx, r, u.stage, runtime.GOARCH, names); err != nil {
				return err
			}
		}
	}
	for _, name := range []string{"project-alpha", "alpha-updater"} {
		v, e := executableVersion(ctx, filepath.Join(u.stage, name), name)
		if e != nil {
			return e
		}
		if v != r.Tag {
			return fmt.Errorf("%s version %s does not match release %s", name, v, r.Tag)
		}
	}
	return nil
}

func (u *updateRun) checkUpdater() error {
	o := u.effectiveOptions()
	if o.servicesOnly {
		return nil
	}
	configured, err := prepareConfiguredUpdater(o.command, o.binDir, o.role)
	if err != nil {
		return fmt.Errorf("configured updater: %w", err)
	}
	if o.prepared != nil {
		var saved *configuredUpdater
		if err = json.Unmarshal(o.prepared.Updater, &saved); err != nil {
			return fmt.Errorf("invalid prepared updater: %w", err)
		}
		if (saved == nil) != (configured == nil) || saved != nil && *saved != *configured {
			return fmt.Errorf("configured updater changed after preparation; prepare again")
		}
	}
	u.configured = configured
	return nil
}

func (u *updateRun) planServices(ctx context.Context, out io.Writer) error {
	o := u.effectiveOptions()
	if o.role != "worker" {
		return nil
	}
	var err error
	stage, db := u.stage, u.db
	if b, e := exec.CommandContext(ctx, filepath.Join(stage, "rootless-docker"), "--help").CombinedOutput(); e != nil {
		return fmt.Errorf("rootless-docker cannot run: %w: %s", e, b)
	}
	var containers *containerPlan
	if o.prepared != nil {
		if err = json.Unmarshal(o.prepared.Containers, &containers); err != nil {
			return fmt.Errorf("invalid prepared container plan: %w", err)
		}
		if containers == nil {
			return fmt.Errorf("prepared service update has no container plan; prepare again")
		}
	} else {
		containers, err = prepareContainers(ctx, db, stage, o.docker, out)
		if err != nil {
			return err
		}
	}
	if err = containers.verify(ctx, db, o.docker); err != nil {
		return err
	}
	u.containers = containers
	return nil
}

func (u *updateRun) savePreparation(out io.Writer) error {
	o, r, stage := u.effectiveOptions(), u.release, u.stage
	raw, err := json.Marshal(u.containers)
	if err != nil {
		return err
	}
	updater, err := json.Marshal(u.configured)
	if err != nil {
		return err
	}
	p := &PreparedUpdate{Stage: stage, Tag: r.Tag, Installed: u.installed, Schema: u.schema, Hashes: map[string]string{}, Containers: raw, Updater: updater}
	for _, f := range append(releaseFiles(o.role), binary{source: "release.tar.gz"}) {
		hash, err := fileHash(filepath.Join(stage, f.source))
		if err != nil {
			return err
		}
		p.Hashes[f.source] = hash
	}
	if err := o.prepare(p); err != nil {
		return err
	}
	u.stage = ""
	fmt.Fprintf(out, "已下载并校验 %s，准备停服安装。\n", r.Tag)
	return nil
}

func (u *updateRun) runMigration(ctx context.Context, out io.Writer) error {
	o := u.effectiveOptions()
	if u.db == nil || o.servicesOnly {
		return nil
	}
	cmd := exec.CommandContext(ctx, filepath.Join(o.binDir, "alpha-updater"), "_migrate", o.role, o.directory)
	cmd.ExtraFiles = []*os.File{u.lock}
	if u.containers != nil {
		cmd.Env = append(os.Environ(), migrationEndpoint+"="+u.containers.Endpoint)
	}
	// Do not kill the migration process on Ctrl-C: wait for its atomic transaction
	// to finish so the parent can reliably decide whether to restore binaries.
	cmd.Cancel = func() error { return os.ErrProcessDone }
	b, e := cmd.CombinedOutput()
	if e != nil {
		var after int
		queryErr := u.db.SQL.QueryRow("PRAGMA user_version").Scan(&after)
		if queryErr != nil || after != u.schema {
			return fmt.Errorf("%w: process error %v, schema %d -> %d, query error %v: %s", errMigrationUncertain, e, u.schema, after, queryErr, b)
		}
		return fmt.Errorf("release migration failed: %w: %s", e, b)
	}
	fmt.Fprint(out, string(b))
	return nil
}

func (u *updateRun) commitContainersAndDatabase(ctx context.Context, out io.Writer) error {
	if u.containers == nil {
		return u.runMigration(ctx, out)
	}
	prior, err := u.containers.apply(ctx, u.opts.binDir, u.opts.docker, out)
	if err != nil {
		return err
	}
	if err = u.runMigration(ctx, out); err != nil {
		if errors.Is(err, errMigrationUncertain) {
			return err
		}
		return errors.Join(err, prior.restore())
	}
	return nil
}

func (u *updateRun) commitInstall(ctx context.Context, out io.Writer) error {
	prior, err := u.configured.apply(u.opts.binDir, out)
	if err != nil {
		return err
	}
	if err = u.commitContainersAndDatabase(ctx, out); err != nil && !errors.Is(err, errMigrationUncertain) && !errors.Is(err, errContainerUncertain) {
		return errors.Join(err, prior.restore())
	}
	return err
}

func run(ctx context.Context, opts options, g github, out io.Writer) error {
	if opts.docker == nil {
		opts.docker = runDocker
	}
	u := updateRun{opts: opts, role: opts.role, servicesOnly: opts.servicesOnly}
	defer u.close()
	if err := u.openDatabase(); err != nil {
		return err
	}
	if u.opts.databaseOnly {
		return u.migrateOnly(out)
	}
	proceed, err := u.plan(ctx, g, out)
	if err != nil || !proceed {
		return err
	}
	o, r := u.effectiveOptions(), u.release
	if o.bootstrap {
		return bootstrapRelease(ctx, o, r, g, out)
	}
	if err := u.stageRelease(ctx, g); err != nil {
		return err
	}
	if err := u.checkUpdater(); err != nil {
		return err
	}
	updaterLock, err := u.configured.lock(o.binDir)
	if err != nil {
		return err
	}
	if updaterLock != nil {
		defer updaterLock.Close()
	}
	if err := u.planServices(ctx, out); err != nil {
		return err
	}
	if o.servicesOnly && len(u.containers.Updates) == 0 {
		fmt.Fprintln(out, "服务容器无需重建，等待运行中的 worker 验收运维容器。若已停服，请按原配置启动 worker。")
		if err := writeServiceSync(o.directory, r.Tag, "completed"); err != nil {
			return err
		}
		if o.prepare != nil {
			// No handoff follows a live, services-only update.
			return WriteJSON(filepath.Join(o.directory, "update-result.json"), ServiceResult{State: "verifying", Tag: r.Tag})
		}
		return nil
	}
	if o.prepare != nil {
		return u.savePreparation(out)
	}
	backup := ""
	if u.db != nil && !o.servicesOnly {
		backup, err = backupDatabase(u.db, out)
		if err != nil {
			return err
		}
	}
	if err = install(o.binDir, u.stage, u.files, backup, func() error { return u.commitInstall(ctx, out) }, out); err != nil {
		return err
	}
	if o.role == "worker" {
		if err = writeServiceSync(o.directory, r.Tag, "completed"); err != nil {
			return fmt.Errorf("服务容器已更新，但保存同步结果失败：%w", err)
		}
		fmt.Fprintf(out, "已安装 %s，请按原配置启动 worker，等待节点运维容器通过启动检查。\n", r.Tag)
		return nil
	}
	fmt.Fprintf(out, "已更新至 %s；请按原配置启动 %s 服务。\n", r.Tag, o.role)
	return nil
}

func executableVersion(ctx context.Context, path, name string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("expected a regular executable: %s", path)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("query version of %s: %w: %s", path, err, b)
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 || fields[0] != name {
		return "", fmt.Errorf("unexpected version output from %s: %s", path, b)
	}
	return fields[1], nil
}

func backupDatabase(db *platform.Database, out io.Writer) (string, error) {
	path := filepath.Join(db.Directory, "platform.sqlite3.backup-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := db.BackupDatabase(path); err != nil {
		return "", fmt.Errorf("backup database: %w", err)
	}
	fmt.Fprintf(out, "数据库备份：%s\n", path)
	return path, nil
}
