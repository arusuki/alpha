package updater

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"project-alpha/internal/platform"
)

const serviceManifest = "node-services.json"

type serviceImage struct {
	Name, Image, Dockerfile string
	Binaries                []string
	Entrypoint              []string
}

// Resolved Compose documents contain environment values: keep them private and
// durable. Compose records their paths on replacement containers for later updates.
type containerUpdate struct {
	Name, Service, Project, ID, Image, NextImage string
	Before, After                                json.RawMessage
	Inspection                                   json.RawMessage
	Running                                      bool
}
type containerPlan struct {
	Endpoint string
	Updates  []containerUpdate

	Workspace workspaceImage
}

type dockerCommand func(context.Context, string, []string, []byte) ([]byte, error)

func runDocker(ctx context.Context, endpoint string, args []string, input []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", endpoint}, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	// Explicit endpoint and private resolved Compose files are authoritative.
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(env, "=")
		if !strings.HasPrefix(key, "COMPOSE_") && !slices.Contains([]string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"}, key) {
			cmd.Env = append(cmd.Env, env)
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" &&
			(strings.Contains(stderr.String(), "No such image:") || strings.Contains(stderr.String(), "No such object:")) {
			return nil, errImageMissing
		}
		// Compose diagnostics can contain interpolated credentials; do not copy
		// the full resolved document or command output into web-visible errors.
		return nil, fmt.Errorf("docker %s failed: %w; check Docker access and Compose configuration as the service account (sudo is not invoked)", args[0], err)
	}
	return raw, nil
}

type serviceInspection struct {
	ID, Image, Name string
	Mounts          []struct{ Type, Source, Destination string }
	Config          struct {
		Labels               map[string]string
		Env, Cmd, Entrypoint []string
		User                 string
	}
	HostConfig struct {
		AutoRemove    bool
		RestartPolicy struct {
			Name              string
			MaximumRetryCount int
		}
	}
	State struct {
		Running, Paused, Dead, Restarting bool
		Status                            string
	}
}

func composeStrings(values []string) []string {
	if values == nil {
		return nil
	}
	escaped := make([]string, len(values))
	for i, value := range values {
		escaped[i] = strings.ReplaceAll(value, "$", "$$")
	}
	return escaped
}

func inspectService(ctx context.Context, run dockerCommand, endpoint, id string) (serviceInspection, json.RawMessage, error) {
	var c serviceInspection
	raw, err := run(ctx, endpoint, []string{"container", "inspect", id}, nil)
	if err != nil {
		return c, nil, err
	}
	var all []json.RawMessage
	if err = json.Unmarshal(raw, &all); err != nil || len(all) != 1 {
		return c, nil, errors.New("invalid service container inspection")
	}
	if err = json.Unmarshal(all[0], &c); err != nil {
		return c, nil, err
	}
	// Ignore timestamps, PID and restart counters; changes to configuration,
	// image or desired running state still invalidate an online preparation.
	var doc map[string]json.RawMessage
	if err = json.Unmarshal(all[0], &doc); err != nil {
		return c, nil, err
	}
	// Docker does not guarantee Mounts order across identical inspections.
	var mounts []map[string]any
	if err = json.Unmarshal(doc["Mounts"], &mounts); err != nil {
		return c, nil, err
	}
	slices.SortFunc(mounts, func(a, b map[string]any) int {
		return strings.Compare(fmt.Sprint(a["Destination"]), fmt.Sprint(b["Destination"]))
	})
	doc["Mounts"], err = json.Marshal(mounts)
	if err != nil {
		return c, nil, err
	}
	snapshot, err := json.Marshal(map[string]any{"Id": c.ID, "Image": c.Image, "Name": c.Name, "Config": doc["Config"], "HostConfig": doc["HostConfig"], "Mounts": doc["Mounts"], "Running": c.State.Running || c.State.Restarting})
	return c, snapshot, err
}

func containerEndpoint(db *platform.Database) (string, error) {
	var raw string
	err := db.SQL.QueryRow("SELECT value FROM container_settings WHERE id=1").Scan(&raw)
	if err != nil {
		return "", fmt.Errorf("read worker Docker configuration: %w", err)
	}
	var c struct{ Endpoint string }
	if err = json.Unmarshal([]byte(raw), &c); err != nil {
		return "", err
	}
	path := strings.TrimPrefix(c.Endpoint, "unix://")
	if !strings.HasPrefix(c.Endpoint, "unix://") || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\n\r") {
		return "", errors.New("container update requires a local unix:// Docker endpoint")
	}
	return c.Endpoint, nil
}

func prepareContainers(ctx context.Context, db *platform.Database, stage string, run dockerCommand, out io.Writer) (*containerPlan, error) {
	return planContainers(ctx, db, stage, run, out, false)
}

// During migration the installer has already prepared the images. Only inspect them.
func planContainers(ctx context.Context, db *platform.Database, stage string, run dockerCommand, out io.Writer, inspectOnly bool) (*containerPlan, error) {
	endpoint, err := containerEndpoint(db)
	if err != nil {
		return nil, err
	}
	p := &containerPlan{Endpoint: endpoint, Updates: []containerUpdate{}}
	images, err := serviceImages(stage)
	if err != nil {
		return nil, err
	}
	p.Workspace, err = prepareWorkspaceImage(ctx, run, inspectOnly, out)
	if err != nil {
		return nil, err
	}
	for _, image := range images {
		raw, err := run(ctx, endpoint, []string{"container", "ls", "--all", "--no-trunc", "--filter", "label=project-alpha.service=" + image.Name, "--format", "{{.ID}}"}, nil)
		if err != nil {
			return nil, err
		}
		ids := strings.Fields(string(raw))
		if len(ids) == 0 {
			fmt.Fprintf(out, "服务容器 %s 未部署，跳过。\n", image.Name)
			continue
		}
		if len(ids) != 1 {
			return nil, fmt.Errorf("%s service container is not unique", image.Name)
		}
		c, snapshot, err := inspectService(ctx, run, endpoint, ids[0])
		if err != nil {
			return nil, err
		}
		if c.ID != ids[0] || c.Config.Labels["project-alpha.service"] != image.Name || c.State.Paused || c.State.Dead || c.State.Status == "removing" || c.HostConfig.AutoRemove {
			return nil, fmt.Errorf("%s container identity/state does not permit updating", image.Name)
		}
		project, service := c.Config.Labels["com.docker.compose.project"], c.Config.Labels["com.docker.compose.service"]
		config, spec, err := composeConfig(ctx, run, endpoint, project, service, c)
		if err != nil {
			return nil, err
		}
		before, err := json.Marshal(config)
		if err != nil {
			return nil, err
		}
		next, err := serviceImageID(ctx, run, endpoint, stage, image, inspectOnly)
		if err != nil {
			return nil, err
		}
		setServiceImage(spec, image, next)
		after, err := json.Marshal(config)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(before, after) {
			fmt.Fprintf(out, "服务容器 %s 镜像及配置已一致，跳过重建。\n", image.Name)
			continue
		}
		p.Updates = append(p.Updates, containerUpdate{Name: image.Name, Service: service, Project: project, ID: c.ID, Image: c.Image, NextImage: next, Before: before, After: after, Inspection: snapshot, Running: c.State.Running || c.State.Restarting})
		fmt.Fprintf(out, "已准备服务容器镜像：%s\n", image.Name)
	}
	return p, nil
}

func serviceImages(stage string) ([]serviceImage, error) {
	var manifest struct{ Services []serviceImage }
	raw, err := os.ReadFile(filepath.Join(stage, serviceManifest))
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&manifest); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, image := range manifest.Services {
		if !slices.Contains([]string{"rootless-docker", "dram-bw", "tetragon"}, image.Name) || seen[image.Name] {
			return nil, errors.New("invalid or duplicate service image")
		}
		seen[image.Name] = true
		if image.Image == "" && (len(image.Binaries) == 0 || image.Dockerfile == "") {
			return nil, errors.New("invalid service build context")
		}
		for _, binary := range image.Binaries {
			if !slices.Contains([]string{"rootless-docker", "dram-bwd"}, binary) {
				return nil, errors.New("invalid service binary")
			}
		}
	}
	if len(seen) != 3 {
		return nil, errors.New("release service manifest must describe all three node services")
	}
	return manifest.Services, nil
}

func composeConfig(ctx context.Context, run dockerCommand, endpoint, project, service string, c serviceInspection) (map[string]any, map[string]any, error) {
	labels := c.Config.Labels
	if project == "" || service == "" || labels["com.docker.compose.project.config_files"] == "" {
		return nil, nil, fmt.Errorf("%s is not a Compose-managed service; configure its deployment before updating", c.Name)
	}
	args := []string{"compose", "--project-name", project}
	if dir := labels["com.docker.compose.project.working_dir"]; dir != "" {
		args = append(args, "--project-directory", dir)
	}
	for _, env := range strings.Split(labels["com.docker.compose.project.environment_file"], ",") {
		if env != "" {
			args = append(args, "--env-file", env)
		}
	}
	for _, file := range strings.Split(labels["com.docker.compose.project.config_files"], ",") {
		if !filepath.IsAbs(file) {
			return nil, nil, errors.New("Compose config path must be absolute")
		}
		args = append(args, "-f", file)
	}
	raw, err := run(ctx, endpoint, append(args, "config", "--format", "json"), nil)
	if err != nil {
		return nil, nil, err
	}
	var config map[string]any
	if err = json.Unmarshal(raw, &config); err != nil {
		return nil, nil, err
	}
	services, ok := config["services"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("Compose services missing")
	}
	spec, ok := services[service].(map[string]any)
	if !ok {
		return nil, nil, errors.New("Compose service missing")
	}
	// Node services are standalone. Avoid persisting stale image settings
	// for unrelated services into the new deployment's Compose document.
	if deps, ok := spec["depends_on"].(map[string]any); ok && len(deps) > 0 {
		return nil, nil, fmt.Errorf("%s has Compose dependencies; services must be independently managed", c.Name)
	}
	config["services"] = map[string]any{service: spec}
	// Keep the resolved deployment (mounts, namespaces, logging, GIDs) and
	// reflect runtime settings saved through the node management UI.
	delete(spec, "build")
	delete(spec, "pull_policy")
	delete(spec, "profiles")
	spec["image"] = c.Image
	spec["container_name"] = strings.TrimPrefix(c.Name, "/")
	spec["entrypoint"], spec["command"], spec["user"] = composeStrings(c.Config.Entrypoint), composeStrings(c.Config.Cmd), c.Config.User
	env := map[string]string{}
	for _, item := range c.Config.Env {
		k, v, _ := strings.Cut(item, "=")
		env[k] = strings.ReplaceAll(v, "$", "$$")
	}
	spec["environment"] = env
	restart := c.HostConfig.RestartPolicy.Name
	if restart == "" {
		restart = "no"
	}
	if restart == "on-failure" && c.HostConfig.RestartPolicy.MaximumRetryCount > 0 {
		restart += ":" + strconv.Itoa(c.HostConfig.RestartPolicy.MaximumRetryCount)
	}
	spec["restart"] = restart
	return config, spec, nil
}

func serviceImageID(ctx context.Context, run dockerCommand, endpoint, stage string, image serviceImage, inspectOnly bool) (string, error) {
	var err error
	ref := image.Image
	if ref == "" {
		digest := sha256.New()
		digest.Write([]byte(image.Dockerfile))
		for _, binary := range image.Binaries {
			hash, err := fileHash(filepath.Join(stage, binary))
			if err != nil {
				return "", err
			}
			digest.Write([]byte(binary + ":" + hash))
		}
		hash := fmt.Sprintf("%x", digest.Sum(nil))
		ref = "project-alpha-" + image.Name + ":update-" + hash[:16]
		if !inspectOnly {
			input, err := serviceBuildContext(stage, image)
			if err != nil {
				return "", err
			}
			_, err = run(ctx, endpoint, []string{"build", "--network=none", "--pull=false", "--tag", ref, "-"}, input)
			if err != nil {
				return "", fmt.Errorf("prepare %s image: %w", image.Name, err)
			}
		}
	} else if !inspectOnly {
		if _, err = run(ctx, endpoint, []string{"pull", ref}, nil); err != nil {
			return "", fmt.Errorf("prepare %s image: %w", image.Name, err)
		}
	}
	next, err := imageID(ctx, run, endpoint, ref)
	if err != nil {
		return "", fmt.Errorf("release service image %s is unavailable: %w", image.Name, err)
	}
	return next, nil
}

func serviceBuildContext(stage string, image serviceImage) ([]byte, error) {
	var input bytes.Buffer
	tw := tar.NewWriter(&input)
	if err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(image.Dockerfile))}); err != nil {
		return nil, err
	}
	if _, err := tw.Write([]byte(image.Dockerfile)); err != nil {
		return nil, err
	}
	for _, name := range image.Binaries {
		binary, readErr := os.ReadFile(filepath.Join(stage, name))
		if readErr != nil {
			return nil, readErr
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(binary))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(binary); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return input.Bytes(), nil
}

func setServiceImage(spec map[string]any, image serviceImage, next string) {
	spec["image"] = next
	if len(image.Entrypoint) > 0 {
		spec["entrypoint"] = image.Entrypoint
	}
	if image.Name == "dram-bw" {
		labels, _ := spec["labels"].(map[string]any)
		if labels == nil {
			labels = map[string]any{}
		}
		labels["project-alpha.dram-settings"] = "2"
		spec["pid"] = "host"
		spec["userns_mode"] = "host"
		volumes, _ := spec["volumes"].([]any)
		for _, target := range []string{"/run/dram-bw-manager", "/var/lib/dram-bw-manager"} {
			found := false
			for _, v := range volumes {
				if mount, ok := v.(map[string]any); ok && mount["target"] == target {
					found = true
					break
				}
			}
			if !found {
				volumes = append(volumes, map[string]any{"type": "bind", "source": target, "target": target})
			}
		}
		spec["volumes"] = volumes
		spec["labels"] = labels
	}
}

func (p *containerPlan) verify(ctx context.Context, db *platform.Database, run dockerCommand) error {
	endpoint, err := containerEndpoint(db)
	if err != nil {
		return err
	}
	if endpoint != p.Endpoint {
		return errors.New("Docker endpoint changed after preparation")
	}
	if p.Workspace.Ref != platform.WorkspaceImage() {
		return errors.New("节点运维镜像配置已改变，请重新准备更新")
	}
	if id, err := imageID(ctx, run, platform.WorkspaceEndpoint, p.Workspace.Ref); err != nil {
		return fmt.Errorf("无法复核节点运维镜像 %s：%w", p.Workspace.Ref, err)
	} else if id != p.Workspace.ID {
		return fmt.Errorf("节点运维镜像 %s 已改变，请重新准备更新", p.Workspace.Ref)
	}
	for _, u := range p.Updates {
		raw, err := run(ctx, p.Endpoint, []string{"container", "ls", "--all", "--no-trunc", "--filter", "label=project-alpha.service=" + u.Name, "--format", "{{.ID}}"}, nil)
		if err != nil {
			return err
		}
		if ids := strings.Fields(string(raw)); len(ids) != 1 || ids[0] != u.ID {
			return fmt.Errorf("%s service identity changed after preparation", u.Service)
		}
		c, snapshot, err := inspectService(ctx, run, p.Endpoint, u.ID)
		if err != nil {
			return err
		}
		if c.State.Paused || c.State.Dead || c.State.Status == "removing" || !bytes.Equal(snapshot, u.Inspection) {
			return fmt.Errorf("%s service changed after preparation; prepare again", u.Service)
		}
		for _, id := range []string{u.Image, u.NextImage} {
			if _, err := run(ctx, p.Endpoint, []string{"image", "inspect", id}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// Install uses only prepared image IDs, never a registry or a build. A failed
// replacement restores every attempted service, including the failing one.
func (p *containerPlan) apply(ctx context.Context, directory string, run dockerCommand, out io.Writer) (func() error, error) {
	if len(p.Updates) == 0 {
		return func() error { return nil }, nil
	}
	deployment, err := os.MkdirTemp(directory, ".alpha-service-deploy-")
	if err != nil {
		return nil, err
	}
	for i, u := range p.Updates {
		for _, item := range []struct {
			suffix string
			data   json.RawMessage
		}{{"before", u.Before}, {"after", u.After}} {
			var doc any
			if err = json.Unmarshal(item.data, &doc); err != nil {
				return nil, err
			}
			if err = WriteJSON(filepath.Join(deployment, fmt.Sprintf("%d-%s.json", i, item.suffix)), doc); err != nil {
				return nil, err
			}
		}
	}
	if err = WriteJSON(filepath.Join(deployment, "plan.json"), p); err != nil {
		return nil, err
	}
	if err = syncDirectory(directory); err != nil {
		return nil, err
	}
	// This path is also recoverable if the process dies during Compose up.
	f, err := os.OpenFile(filepath.Join(directory, ".alpha-update-pending"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_, writeErr := fmt.Fprintf(f, "container_plan=%s\n", filepath.Join(deployment, "plan.json"))
	err = errors.Join(writeErr, f.Sync(), f.Close())
	if err != nil {
		return nil, err
	}
	last := -1
	rollback := func() error {
		recovery, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		var errs []error
		for i := last; i >= 0; i-- {
			if err := p.replace(recovery, run, p.Updates[i], filepath.Join(deployment, fmt.Sprintf("%d-before.json", i)), p.Updates[i].Image, false); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) != 0 {
			return fmt.Errorf("%w: container rollback failed: %v; inspect %s", errContainerUncertain, errors.Join(errs...), deployment)
		}
		return nil
	}
	for i, u := range p.Updates {
		last = i
		fmt.Fprintf(out, "更新服务容器：%s（保留原启停状态）\n", u.Service)
		if err = p.replace(ctx, run, u, filepath.Join(deployment, fmt.Sprintf("%d-after.json", i)), u.NextImage, true); err != nil {
			return nil, errors.Join(err, rollback())
		}
	}
	return rollback, nil
}

var errContainerUncertain = errors.New("container update outcome requires inspection")

func (p *containerPlan) replace(ctx context.Context, run dockerCommand, u containerUpdate, file, image string, updated bool) error {
	args := []string{"compose", "--project-name", u.Project, "-f", file}
	if _, err := run(ctx, p.Endpoint, append(slices.Clone(args), "up", "--no-build", "--pull", "never", "--no-deps", "--force-recreate", "--no-start", u.Service), nil); err != nil {
		return err
	}
	if u.Running {
		if _, err := run(ctx, p.Endpoint, append(slices.Clone(args), "start", u.Service), nil); err != nil {
			return err
		}
	}
	raw, err := run(ctx, p.Endpoint, append(slices.Clone(args), "ps", "--all", "--quiet", u.Service), nil)
	if err != nil {
		return err
	}
	ids := strings.Fields(string(raw))
	if len(ids) != 1 {
		return fmt.Errorf("%s replacement container is not unique", u.Service)
	}
	deadline := time.Now().Add(45 * time.Second)
	stable := time.Now()
	for {
		c, _, err := inspectService(ctx, run, p.Endpoint, ids[0])
		if err != nil {
			return err
		}
		if c.Image != image || c.Config.Labels["project-alpha.service"] != u.Name || c.Config.Labels["com.docker.compose.project"] != u.Project || c.Config.Labels["com.docker.compose.service"] != u.Service {
			return errors.New("replacement service identity mismatch")
		}
		if !u.Running {
			if c.State.Running || c.State.Restarting {
				return errors.New("stopped service was unexpectedly started")
			}
			return nil
		}
		if c.State.Running && !c.State.Restarting && !c.State.Dead && !c.State.Paused {
			if time.Since(stable) >= time.Second {
				if u.Name == "dram-bw" && updated {
					for _, command := range []string{"status", "bindings"} {
						probe, cancel := context.WithTimeout(ctx, 5*time.Second)
						_, err = run(probe, p.Endpoint, []string{"exec", "--env", "ROOTLESS_CONTROL_SOCKET=/run/dram-bw-manager/control.sock", c.ID, "/rootless-docker", command}, nil)
						cancel()
						if err != nil {
							break
						}
					}
					if err == nil {
						return nil
					}
				} else if u.Name != "rootless-docker" {
					return nil
				}
				if u.Name == "rootless-docker" {
					// Verify the new manager's actual control protocol, not just a
					// running container. Old-image rollback only requires status.
					probe, cancel := context.WithTimeout(ctx, 5*time.Second)
					err = probeRootless(probe, c, "status")
					cancel()
					if err == nil {
						if !updated {
							return nil
						}
						probe, cancel = context.WithTimeout(ctx, 5*time.Second)
						err = probeRootless(probe, c, "bindings")
						cancel()
						if err == nil {
							return nil
						}
					}
				}
			}
		} else {
			stable = time.Now()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not become ready after replacement: %v", u.Service, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// The manager enters the host mount namespace, so docker exec cannot rely on
// the image's executable path. Probe the same host socket used by the worker.
func probeRootless(ctx context.Context, c serviceInspection, command string) error {
	socket := ""
	for _, mount := range c.Mounts {
		if mount.Type == "bind" && mount.Destination == "/run/rootless-docker" && filepath.IsAbs(mount.Source) {
			socket = filepath.Join(mount.Source, "control.sock")
		}
	}
	if socket == "" {
		return errors.New("rootless management socket bind mount is missing")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	body, _ := json.Marshal(map[string]any{"args": []string{command}})
	request, err := http.NewRequestWithContext(ctx, "POST", "http://rootless/_rootless/control", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var result struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&result); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || result.Error != "" {
		return fmt.Errorf("rootless %s failed (%d): %s", command, response.StatusCode, result.Error)
	}
	return nil
}
