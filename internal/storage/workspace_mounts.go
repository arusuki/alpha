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
)

const (
	opsName     = "project-alpha-ops"
	opsLabel    = "project-alpha.storage-workspace"
	planLabel   = opsLabel + ".mounts"
	opsEndpoint = "unix:///var/run/docker.sock"
	opsHelper   = "/opt/alpha-workspace"
)

var dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type workspaceSource struct {
	Destination string `json:"destination"`
	Alias       string `json:"alias"`
	source      string
}

type workspaceTarget struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Sources []workspaceSource `json:"sources"`
	Warning string            `json:"warning,omitempty"`
	started string
}

type workspacePlan struct {
	targets []workspaceTarget
	mounts  []string
	digest  string
	image   string
}

type inspectedTarget struct {
	ID, Name, Status, Started string
	Driver                    map[string]string
	Mounts                    []struct{ Type, Source, Destination string }
	Internal                  bool
}

// Request only mount and identity metadata. Never pass a container's environment to the browser.
const targetFormat = `{"id":{{json .Id}},"name":{{json .Name}},"status":{{json .State.Status}},"started":{{json .State.StartedAt}},"driver":{{json .GraphDriver.Data}},"mounts":{{json .Mounts}},"internal":{{if or (index .Config.Labels "project-alpha.storage-workspace") (index .Config.Labels "project-alpha.scan-helper")}}true{{else}}false{{end}}}`

func (node *nodeWorkspace) docker(ctx context.Context, args ...string) (string, error) {
	return node.run(ctx, append([]string{"--host", opsEndpoint}, args...), 15)
}

func (node *nodeWorkspace) inspect(ctx context.Context, ids []string) ([]workspaceTarget, error) {
	args := []string{"container", "inspect", "--format", targetFormat}
	raw, err := node.docker(ctx, append(args, ids...)...)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	targets := make([]workspaceTarget, 0, len(ids))
	for _, id := range ids {
		var c inspectedTarget
		if err := decoder.Decode(&c); err != nil || c.ID != id || c.Internal || c.Status != "running" || c.Started == "" {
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
	prefix := "/mnt/" + c.Name
	if merged := c.Driver["MergedDir"]; validMountSource(merged) && filepath.Base(merged) == "merged" {
		t.Sources = append(t.Sources, workspaceSource{"/", prefix + "/rootfs", merged})
	} else {
		t.Warning = "Docker 未提供可挂载的合并根目录"
	}
	for _, m := range c.Mounts {
		if (m.Type != "bind" && m.Type != "volume") || !validMountSource(m.Source) {
			continue
		}
		switch m.Destination {
		case "/workspace", "/home", "/data":
			t.Sources = append(t.Sources, workspaceSource{m.Destination, prefix + m.Destination, m.Source})
		}
	}
	slices.SortFunc(t.Sources, func(a, b workspaceSource) int { return strings.Compare(a.Destination, b.Destination) })
	return t
}

func validMountSource(path string) bool {
	if path == "/" || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, ",\x00\r\n\"") {
		return false
	}
	for _, root := range []string{"/dev", "/proc", "/sys", "/run", "/var/run", "/etc"} {
		if within(path, root) {
			return false
		}
	}
	return true
}

func (node *nodeWorkspace) plan(ctx context.Context) (workspacePlan, error) {
	var plan workspacePlan
	out, err := node.docker(ctx, "ps", "--filter", "status=running", "--no-trunc", "--format", inventoryFormat)
	if err != nil {
		return plan, err
	}
	list, err := parseDockerInventory(out)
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
		targets, err := node.inspect(ctx, ids[:count])
		if err != nil {
			return plan, err
		}
		plan.targets = append(plan.targets, targets...)
		ids = ids[count:]
	}
	slices.SortFunc(plan.targets, func(a, b workspaceTarget) int { return strings.Compare(a.Name, b.Name) })
	plan.image = os.Getenv("PROJECT_ALPHA_WORKSPACE_IMAGE")
	if plan.image == "" {
		plan.image = "python:3.12-slim-bookworm"
	}
	hash := sha256.New()
	fmt.Fprintln(hash, plan.image)
	for _, target := range plan.targets {
		fmt.Fprintln(hash, target.ID, target.Name, target.started)
		for _, src := range target.Sources {
			mount := "type=bind,src=" + src.source + ",dst=" + src.Alias + ",readonly,bind-recursive=disabled"
			plan.mounts = append(plan.mounts, mount)
			fmt.Fprintln(hash, mount)
		}
	}
	plan.digest = fmt.Sprintf("%x", hash.Sum(nil))
	return plan, nil
}

func (plan workspacePlan) runArgs(owner string) ([]string, error) {
	if len(plan.mounts) == 0 {
		return nil, fmt.Errorf("当前节点没有可挂载的业务容器")
	}
	executable, err := os.Executable()
	if err != nil || !validMountSource(executable) || strings.HasSuffix(executable, " (deleted)") {
		return nil, fmt.Errorf("无法挂载当前运维程序，请重启 worker 后重试")
	}
	args := []string{
		"run", "--detach", "--rm", "--pull", "never", "--read-only", "--network", "none",
		"--name", opsName, "--label", opsLabel + "=" + owner, "--label", planLabel + "=" + plan.digest,
		"--cap-drop", "ALL", "--cap-add", "DAC_READ_SEARCH", "--security-opt", "no-new-privileges",
		"--pids-limit", "32", "--memory", "128m", "--cpus", "0.25", "--log-driver", "none",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=16m",
		"--env", "GOMAXPROCS=1", "--env", "GOMEMLIMIT=80MiB", "--mount", "type=bind,src=" + executable + ",dst=" + opsHelper + ",readonly",
	}
	for _, mount := range plan.mounts {
		args = append(args, "--mount", mount)
	}
	return append(args, "--entrypoint", "/bin/sleep", plan.image, strconv.Itoa(int(opsLifetime.Seconds()))), nil
}
