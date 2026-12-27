package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"project-alpha/internal/platform"
)

const (
	opsLabel    = "project-alpha.storage-workspace"
	planLabel   = opsLabel + ".mounts"
	opsHelper   = "/opt/alpha-workspace"
	indexSocket = "/run/alpha-index.sock"
)

var dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type workspaceSource struct {
	Destination string `json:"destination"`
	alias       string
	source      string
}

type workspaceTarget struct {
	Owner      string            `json:"owner,omitempty"`
	Accounting string            `json:"accounting,omitempty"`
	ID         string            `json:"id"`
	Name       string            `json:"-"`
	Sources    []workspaceSource `json:"sources"`
	Warning    string            `json:"warning,omitempty"`
	started    string
	resources  []diskResource
	stopped    bool
}

type workspacePlan struct {
	targets   []workspaceTarget
	resources []diskResource
	mounts    []string
	digest    string
	image     string
	autostart bool
	memoryMiB int
}

type inspectedTarget struct {
	ID, Name, Status, Started, LogPath string
	Driver                             map[string]string
	Mounts                             []struct{ Type, Source, Destination string }
	Internal                           bool
}

// Request only mount and identity metadata. Never pass a container's environment to the browser.
const targetFormat = `{"id":{{json .Id}},"name":{{json .Name}},"status":{{json .State.Status}},"started":{{json .State.StartedAt}},"logPath":{{json .LogPath}},"driver":{{json .GraphDriver.Data}},"mounts":{{json .Mounts}},"internal":{{if index .Config.Labels "project-alpha.storage-workspace"}}true{{else}}false{{end}}}`

func (node *nodeWorkspace) docker(ctx context.Context, args ...string) (string, error) {
	return node.run(ctx, append([]string{"--host", platform.WorkspaceEndpoint}, args...), 15)
}

func (node *nodeWorkspace) inspect(ctx context.Context, ids []string) ([]workspaceTarget, error) {
	return node.inspectTargets(ctx, ids, false)
}

func (node *nodeWorkspace) inspectTargets(ctx context.Context, ids []string, inventory bool) ([]workspaceTarget, error) {
	args := []string{"container", "inspect", "--format", targetFormat}
	raw, err := node.docker(ctx, append(args, ids...)...)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	targets := make([]workspaceTarget, 0, len(ids))
	for _, id := range ids {
		var c inspectedTarget
		if err := decoder.Decode(&c); err != nil || c.ID != id || c.Internal || !inventory && c.Status != "running" || c.Started == "" {
			return nil, fmt.Errorf("容器列表已变化或无法核实，请刷新重试")
		}
		c.Name = strings.TrimPrefix(c.Name, "/")
		if !dockerName.MatchString(c.Name) {
			return nil, fmt.Errorf("容器名无效")
		}
		targets = append(targets, c.target())
	}
	return targets, nil
}

func (c inspectedTarget) target() workspaceTarget {
	t := workspaceTarget{ID: c.ID, Name: c.Name, started: c.Started, Sources: []workspaceSource{}}
	t.stopped = c.Status != "running"
	prefix := "/mnt/" + c.Name
	if merged := c.Driver["MergedDir"]; validMountSource(merged) && filepath.Base(merged) == "merged" {
		t.Sources = append(t.Sources, workspaceSource{"/", prefix + "/rootfs", merged})
	} else {
		t.Warning = "Docker 未提供可挂载的合并根目录"
	}
	upper := c.Driver["UpperDir"]
	t.resources = append(t.resources, diskResource{path: upper, kind: resourceWritableLayer})
	for _, layer := range filepath.SplitList(c.Driver["LowerDir"]) {
		if filepath.Base(layer) == "diff" && validMountSource(layer) {
			t.resources = append(t.resources, diskResource{path: layer, kind: resourceImageLayer})
		}
	}
	if c.LogPath != "" {
		t.resources = append(t.resources, diskResource{path: filepath.Dir(c.LogPath), kind: resourceContainerLog})
	}
	for _, m := range c.Mounts {
		if (m.Type != "bind" && m.Type != "volume") || !validMountSource(m.Source) {
			continue
		}
		t.resources = append(t.resources, diskResource{path: m.Source, kind: resourceMount, destination: m.Destination})
		switch m.Destination {
		case "/workspace", "/home", "/data":
			t.Sources = append(t.Sources, workspaceSource{m.Destination, prefix + m.Destination, m.Source})
		}
	}
	slices.SortFunc(t.resources, func(a, b diskResource) int {
		if a.path != b.path {
			return strings.Compare(a.path, b.path)
		}
		return strings.Compare(a.destination, b.destination)
	})
	slices.SortFunc(t.Sources, func(a, b workspaceSource) int { return strings.Compare(a.Destination, b.Destination) })
	if validMountSource(upper) {
		t.Sources = append(t.Sources, workspaceSource{resourceWritableLayer.label(), prefix + "/upper", upper})
	}
	return t
}

func validMountSource(path string) bool {
	if path == "/" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, ",\x00\r\n\"") {
		return false
	}
	for _, root := range []string{"/dev", "/proc", "/sys", "/run", "/var/run", "/etc"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return false
		}
	}
	return true
}

const memoryConfig = "capacity-memory-mib"

func workspaceMemory(dir string, configured bool) (int, error) {
	raw, err := os.ReadFile(filepath.Join(dir, memoryConfig))
	if os.IsNotExist(err) {
		if configured {
			return 768, nil
		}
		return 128, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 31)
	if err != nil || n < 128 {
		return 0, fmt.Errorf("%s 应为不小于 128 的整数，单位 MiB", memoryConfig)
	}
	return int(n), nil
}

func (node *nodeWorkspace) plan(ctx context.Context, dir string) (workspacePlan, error) {
	plan := workspacePlan{targets: []workspaceTarget{}}
	rules, err := readAttribution(dir)
	if err != nil {
		return plan, err
	}
	plan.autostart = len(rules) > 0
	plan.memoryMiB, err = workspaceMemory(dir, plan.autostart)
	if err != nil {
		return plan, err
	}
	list, err := dockerInventory(ctx, node.run, 15)
	if err != nil {
		return plan, err
	}
	ids := make([]string, 0, len(list))
	for _, row := range list {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	for len(ids) > 0 {
		count := min(64, len(ids))
		targets, err := node.inspectTargets(ctx, ids[:count], true)
		if err != nil {
			return plan, err
		}
		plan.targets = append(plan.targets, targets...)
		ids = ids[count:]
	}
	slices.SortFunc(plan.targets, func(a, b workspaceTarget) int { return strings.Compare(a.Name, b.Name) })
	plan.image = platform.WorkspaceImage()
	hash := sha256.New()
	fmt.Fprintln(hash, plan.image, plan.memoryMiB)
	plan.prepareMounts(Filesystems(), rules)
	for _, target := range plan.targets {
		fmt.Fprintln(hash, target.ID, target.Name, target.started)
	}
	for _, resource := range plan.resources {
		fmt.Fprintf(hash, "%#v\n", resource)
	}
	for _, mount := range plan.mounts {
		fmt.Fprintln(hash, mount)
	}
	plan.digest = fmt.Sprintf("%x", hash.Sum(nil))
	return plan, nil
}

func (plan workspacePlan) runArgs(owner, socket string) ([]string, error) {
	executable, err := os.Executable()
	if err != nil || !validMountSource(executable) || strings.HasSuffix(executable, " (deleted)") {
		return nil, fmt.Errorf("无法挂载当前采集程序，请重启 worker 后重试")
	}
	// Leave room in the cgroup for page cache, kernel metadata and list helpers.
	goMemoryMiB := int64(plan.memoryMiB) * 5 / 8
	args := []string{
		"run", "--rm", "--pull", "never", "--read-only", "--network", "none",
		"--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH", "--security-opt", "no-new-privileges",
		"--pids-limit", "32", "--memory", strconv.Itoa(plan.memoryMiB) + "m", "--cpus", "0.25", "--log-driver", "none",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=16m",
		"--env", "GOMAXPROCS=1", "--env", fmt.Sprintf("GOMEMLIMIT=%dMiB", goMemoryMiB), "--mount", "type=bind,src=" + executable + ",dst=" + opsHelper + ",readonly",
		"--detach", "--name", platform.WorkspaceName, "--label", opsLabel + "=" + owner, "--label", planLabel + "=" + plan.digest,
		"--mount", "type=bind,src=" + socket + ",dst=" + indexSocket + ",readonly",
	}
	for _, mount := range plan.mounts {
		args = append(args, "--mount", mount)
	}
	return append(args, "--entrypoint", opsHelper, plan.image, "workspace-helper", "index"), nil
}
