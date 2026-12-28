package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"project-alpha/internal/containerorigin"
	"project-alpha/internal/platform"
)

type dockerClient struct{ run command }

type command func(context.Context, string, []string, string) (string, error)

func runDocker(ctx context.Context, endpoint string, args []string, input string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return runServiceDocker(ctx, endpoint, args, input)
}

func dockerCommand(ctx context.Context, endpoint string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"--host", endpoint}, args...)...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(s string) bool {
		return strings.HasPrefix(s, "DOCKER_HOST=") || strings.HasPrefix(s, "DOCKER_CONTEXT=")
	})
	cmd.WaitDelay = time.Second
	return cmd
}

// Service shutdown can take the full configured grace period (rootless: 120s).
// Its caller owns the deadline; ordinary container commands remain bounded above.
func runServiceDocker(ctx context.Context, endpoint string, args []string, input string) (string, error) {
	cmd := dockerCommand(ctx, endpoint, args...)
	cmd.Stdin = strings.NewReader(input)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("Docker %s 超时或取消；请刷新状态确认结果: %w", args[0], ctx.Err())
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "", &platform.MissingExecutable{Hint: platform.MissingDockerCLI, Err: err}
	}
	if err != nil {
		// Password-bearing exec failures must never echo stdin back through the API.
		if input != "" {
			return "", fmt.Errorf("Docker %s 失败（密码未回显）: %w", args[0], err)
		}
		return "", fmt.Errorf("Docker %s 失败: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

var (
	fullID    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
)

type inspection = containerorigin.Inspection

func (h dockerClient) daemon(ctx context.Context, endpoint string) (string, error) {
	out, err := h.run(ctx, endpoint, []string{"info", "--format", "{{json .}}"}, "")
	if err != nil {
		return "", err
	}
	var info struct{ ID, OSType string }
	if json.Unmarshal([]byte(out), &info) != nil || info.ID == "" || info.OSType != "linux" {
		return "", fmt.Errorf("无法确认 Linux Docker daemon 身份")
	}
	return info.ID, nil
}

func (h dockerClient) inspect(ctx context.Context, endpoint, ref string) (inspection, error) {
	var c inspection
	if !validName.MatchString(ref) && !fullID.MatchString(ref) {
		return c, fmt.Errorf("容器名或 ID 无效")
	}
	out, err := h.run(ctx, endpoint, []string{"container", "inspect", ref}, "")
	if err != nil {
		return c, err
	}
	return containerorigin.ParseInspection(out, ref)
}

func (h dockerClient) verifyDaemon(ctx context.Context, r Record) error {
	daemon, err := h.daemon(ctx, r.Endpoint)
	if err != nil {
		return err
	}
	if daemon != r.Daemon {
		return fmt.Errorf("Docker daemon 身份改变，拒绝操作容器 %s", r.Name)
	}
	return nil
}

func (h dockerClient) verify(ctx context.Context, r Record) (inspection, error) {
	if err := h.verifyDaemon(ctx, r); err != nil {
		return inspection{}, err
	}
	c, err := h.inspect(ctx, r.Endpoint, r.ID)
	if err != nil {
		return c, fmt.Errorf("无法核实原容器 %s（%s），不会使用同名容器替代: %w", r.Name, r.ID, err)
	}
	if !c.MatchesFingerprint(r.Fingerprint) {
		return c, fmt.Errorf("容器 %s 配置已在平台外修改；请解除接管后用命令行重新导入", r.Name)
	}
	for _, m := range c.Mounts {
		if m.Type == "bind" {
			if err = directory(m.Source); err != nil {
				return c, err
			}
		}
	}
	return c, nil
}
