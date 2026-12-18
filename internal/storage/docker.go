package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"project-alpha/internal/containerorigin"
	"project-alpha/internal/fsutil"
)

type Resource struct {
	Path       string   `json:"path"`
	Kinds      []string `json:"kinds"`
	Containers []string `json:"containers"`
}

// Binding a filesystem entrance grants access, not ownership of the partition.
func (r Resource) accessOnly(entrances stringSet) bool {
	return entrances[r.Path] && slices.Contains(r.Kinds, "bind")
}

// Use the recorded filesystems, never the machine currently viewing a snapshot.
func (s *Snapshot) filesystemEntrances() stringSet {
	paths := stringSet{"/": true}
	for _, fs := range s.Filesystems {
		if path, ok := fs["mount"].(string); ok && filepath.IsAbs(path) {
			paths[path] = true
		}
	}
	return paths
}

type ContainerMount struct {
	Type        string  `json:"type"`
	Source      *string `json:"source"`
	Destination string  `json:"destination"`
	RW          bool    `json:"rw"`
}
type Container struct {
	Rootless          bool             `json:"rootless,omitempty"`
	OriginContainerID string           `json:"origin_container_id,omitempty"`
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	State             string           `json:"state"`
	Image             string           `json:"image"`
	Owner             string           `json:"owner"`
	SizeRW            *int64           `json:"size_rw"`
	UpperPath         *string          `json:"upper_path"`
	Mounts            []ContainerMount `json:"mounts"`
	LogPath           *string          `json:"log_path"`
	WritableLayer     *WritableLayer   `json:"writable_layer,omitempty"`
}
type (
	dockerCommand      func(context.Context, []string, int) (string, error)
	workerProcessGroup struct{}
)

func runDocker(ctx context.Context, args []string, timeout int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	if len(args) >= 2 && args[0] == "--host" {
		// Once discovery resolves its local endpoint, ignore ambient context
		// changes for every subsequent Docker query in this scan.
		cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
			return strings.HasPrefix(entry, "DOCKER_HOST=") || strings.HasPrefix(entry, "DOCKER_CONTEXT=")
		})
	}
	// Workers share their isolated group with Docker so the manager can stop all
	// descendants. Standalone scans own a separate group for each CLI invocation.
	if ctx.Value(workerProcessGroup{}) != true {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if err == syscall.ESRCH {
				return os.ErrProcessDone
			}
			return err
		}
	}
	cmd.WaitDelay = 2 * time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("docker %s: %w", args[0], ctx.Err())
	}
	if err != nil {
		return "", fmt.Errorf("docker %s failed: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(output), nil
}

func stringPointer(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func appendUnique(values []string, s string) []string {
	for _, v := range values {
		if v == s {
			return values
		}
	}
	return append(values, s)
}

func dockerEndpointSocket(endpoint string) (string, error) {
	if !strings.HasPrefix(endpoint, "unix://") {
		return "", fmt.Errorf("Docker endpoint 必须是本机 unix:// 套接字")
	}
	path := strings.TrimPrefix(endpoint, "unix://")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00?#%") {
		return "", fmt.Errorf("Docker endpoint 必须包含规范的本机套接字绝对路径")
	}
	return path, nil
}

// Internal aliases must never count as another business container's shared data.
const inventoryFormat = "{{.ID}}\t{{.Names}}" + `{{if or (.Label "project-alpha.storage-workspace") (.Label "project-alpha.scan-helper")}} internal{{end}}`

func parseDockerInventory(raw string) ([]scanContainer, error) {
	rows := []scanContainer{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields) == 3 && fields[2] == "internal" {
			continue
		}
		if len(fields) != 2 || !containerPattern.MatchString(fields[0]) || !dockerName.MatchString(fields[1]) {
			return nil, fmt.Errorf("Docker 容器列表缺少有效的完整 ID 或名称")
		}
		rows = append(rows, scanContainer{ID: fields[0], Name: fields[1]})
	}
	return rows, nil
}

func discoverEngine(ctx context.Context, config Config, command dockerCommand, progress func(object) error, endpoint string) (object, []Container, []Resource, []Warning, error) {
	timeout := config.DockerTimeout
	containers := []Container{}
	resources := []Resource{}
	warnings := []Warning{}
	fail := func(err error) (object, []Container, []Resource, []Warning, error) { return nil, nil, nil, nil, err }
	var volumes []string
	var listed []scanContainer
	prepared := 0
	report := func(path string, current ...scanContainer) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if progress == nil {
			return nil
		}
		v := object{"phase": "discovering", "path": path, "preparation_done": prepared, "preparation_total": nil, "containers_total": nil, "containers_remaining": nil, "containers_discovered": len(containers), "containers_done": 0, "current_containers": append([]scanContainer{}, current...)}
		if listed != nil {
			v["containers_total"], v["containers_remaining"] = len(listed), len(listed)
		}
		if listed != nil && volumes != nil {
			// Four setup steps, then one item per container and volume. This is
			// measured work completed, not an estimate of time or scanned bytes.
			v["preparation_total"] = 4 + len(listed) + len(volumes)
		}
		return progress(v)
	}
	var host []string
	run := func(args ...string) (string, error) {
		return command(ctx, append(host, args...), timeout)
	}
	readJSON := func(args []string, v any) error {
		out, err := run(args...)
		if err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(out), v); err != nil {
			return fmt.Errorf("docker %s invalid JSON: %w", args[0], err)
		}
		return nil
	}
	if err := report("正在确认本机 Docker 连接"); err != nil {
		return fail(err)
	}
	resolveEndpoint := func() error {
		if endpoint == "" {
			endpoint = os.Getenv("DOCKER_HOST")
			if os.Getenv("DOCKER_CONTEXT") != "" || endpoint == "" {
				var contexts []struct {
					Endpoints map[string]struct{ Host string }
				}
				if err := readJSON([]string{"context", "inspect"}, &contexts); err != nil {
					return err
				}
				if len(contexts) == 0 {
					return fmt.Errorf("Docker context not found")
				}
				endpoint = contexts[0].Endpoints["docker"].Host
			}
		}
		if _, err := dockerEndpointSocket(endpoint); err != nil {
			return fmt.Errorf("run on the Docker host with a local unix:// endpoint; remote Docker paths cannot be scanned locally: %w", err)
		}
		return nil
	}
	if err := resolveEndpoint(); err != nil {
		return fail(err)
	}
	host = []string{"--host", endpoint}
	prepared++
	if err := report("正在读取 Docker 存储配置"); err != nil {
		return fail(err)
	}
	var info struct {
		ID, DockerRootDir, Driver, ServerVersion string
		SecurityOptions                          []string
	}
	if err := readJSON([]string{"info", "--format", "{{json .}}"}, &info); err != nil {
		return fail(err)
	}
	if info.ID == "" || !filepath.IsAbs(info.DockerRootDir) || filepath.Clean(info.DockerRootDir) != info.DockerRootDir {
		return fail(fmt.Errorf("Docker 返回无效的 daemon 身份或数据目录"))
	}
	metadata := object{
		"id": info.ID, "endpoint": endpoint, "root": info.DockerRootDir,
		"root_canonical": fsutil.Canonical(info.DockerRootDir), "driver": nil, "version": nil,
	}
	for key, value := range map[string]string{"driver": info.Driver, "version": info.ServerVersion} {
		if value != "" {
			metadata[key] = value
		}
	}
	rootless := slices.Contains(info.SecurityOptions, "name=rootless")
	if rootless {
		metadata["is_rootless"] = true
	}
	index := map[string]int{}
	resource := func(path, kind, cid string) *string {
		if path == "" {
			return nil
		}
		path = fsutil.Canonical(path)
		i, ok := index[path]
		if !ok {
			i = len(resources)
			index[path] = i
			resources = append(resources, Resource{path, []string{}, []string{}})
		}
		resources[i].Kinds = appendUnique(resources[i].Kinds, kind)
		if cid != "" {
			resources[i].Containers = appendUnique(resources[i].Containers, cid)
		}
		return &path
	}
	prepared++
	if err := report("正在获取 Docker 容器列表"); err != nil {
		return fail(err)
	}
	// Get names with the cheap container list, before any slow --size query.
	idsRaw, err := run("ps", "-a", "--no-trunc", "--format", inventoryFormat)
	if err != nil {
		return fail(err)
	}
	listed, err = parseDockerInventory(idsRaw)
	if err != nil {
		return fail(err)
	}
	prepared++
	if err := report("正在获取 Docker 数据卷列表"); err != nil {
		return fail(err)
	}
	volumesRaw, err := run("volume", "ls", "-q")
	if err != nil {
		return fail(err)
	}
	volumes = strings.Fields(volumesRaw)
	prepared++
	inspectContainer := func(id string) error {
		var records []struct {
			ID     string `json:"Id"`
			Name   string
			State  struct{ Status string }
			Config struct {
				Image  string
				Labels map[string]string
			}
			GraphDriver struct{ Data map[string]string }
			SizeRW      *int64 `json:"SizeRw"`
			Mounts      []struct {
				Type, Source, Destination string
				RW                        bool
			}
			LogPath string
		}
		// --size may walk the writable layer again in the Docker daemon,
		// outside the scanner's CPU and metadata budgets.
		args := []string{"container", "inspect"}
		if config.ScanMode == "fast" {
			args = append(args, "--size")
		}
		if err := readJSON(append(args, id), &records); err != nil {
			return err
		}
		if len(records) != 1 || records[0].ID != id {
			return fmt.Errorf("Docker did not return the requested container %s", id)
		}
		c := records[0]
		upper := c.GraphDriver.Data["UpperDir"]
		owner, ok := c.Config.Labels[config.OwnerLabel]
		if !ok {
			owner = "未标注"
		}
		if c.SizeRW != nil && *c.SizeRW < 0 {
			c.SizeRW = nil
		}
		if rootless {
			owner = containerorigin.RootlessOwner
		}
		row := Container{Rootless: rootless, ID: c.ID, Name: strings.TrimLeft(c.Name, "/"), State: c.State.Status, Image: c.Config.Image, Owner: owner, SizeRW: c.SizeRW, UpperPath: resource(upper, "writable", c.ID), Mounts: []ContainerMount{}, LogPath: stringPointer(c.LogPath)}
		if upper == "" {
			warnings = append(warnings, Warning{row.Name, "Storage driver does not expose UpperDir; physical writable layer usage unavailable"})
		}
		for _, m := range c.Mounts {
			var source *string
			if m.Type == "bind" || m.Type == "volume" {
				source = resource(m.Source, m.Type, c.ID)
			}
			row.Mounts = append(row.Mounts, ContainerMount{m.Type, source, m.Destination, m.RW})
		}
		if c.LogPath != "" {
			resource(filepath.Dir(c.LogPath), "container-data", c.ID)
		}
		containers = append(containers, row)
		return nil
	}
	for offset, item := range listed {
		if err := report(fmt.Sprintf("正在读取容器 %s 的存储配置（%d / %d）", item.Name, offset+1, len(listed)), item); err != nil {
			return fail(err)
		}
		if err := inspectContainer(item.ID); err != nil {
			return fail(err)
		}
		prepared++
		if err := report(fmt.Sprintf("已读取容器 %s 的存储配置（%d / %d）", containers[len(containers)-1].Name, len(containers), len(listed))); err != nil {
			return fail(err)
		}
	}
	inspectVolumes := func() error {
		for offset := 0; offset < len(volumes); offset += 50 {
			end := min(offset+50, len(volumes))
			if err := report(fmt.Sprintf("正在读取第 %d–%d 个 Docker 数据卷的存储路径", offset+1, end)); err != nil {
				return err
			}
			var records []struct{ Name, Driver, Mountpoint string }
			if err := readJSON(append([]string{"volume", "inspect"}, volumes[offset:end]...), &records); err != nil {
				return err
			}
			for _, v := range records {
				if v.Driver == "local" && v.Mountpoint != "" {
					resource(v.Mountpoint, "volume", "")
				} else {
					warnings = append(warnings, Warning{v.Name, "Non-local volume is not scanned"})
				}
			}
			prepared += end - offset
			if err := report(fmt.Sprintf("已处理 %d / %d 个 Docker 数据卷", end, len(volumes))); err != nil {
				return err
			}
		}
		return nil
	}
	if err := inspectVolumes(); err != nil {
		return fail(err)
	}
	if err := report("容器与数据卷准备完成，即将开始文件扫描"); err != nil {
		return fail(err)
	}
	return metadata, containers, resources, warnings, nil
}
