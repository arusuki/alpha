package storage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

type dockerCommand func(context.Context, []string, int) (string, error)

func runDocker(ctx context.Context, args []string, timeout int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	if len(args) >= 2 && args[0] == "--host" {
		// Once discovery resolves its local endpoint, ignore ambient context
		// changes for every subsequent Docker query.
		cmd.Env = dockerEnv()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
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

type dockerEntry struct{ ID, Name string }

// Internal aliases must never count as another business container's shared data.
const inventoryFormat = "{{.ID}}\t{{.Names}}" + `{{if or (.Label "project-alpha.storage-workspace") (.Label "project-alpha.scan-helper")}} internal{{end}}`

func parseDockerInventory(raw string) ([]dockerEntry, error) {
	rows := []dockerEntry{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields) == 3 && fields[2] == "internal" {
			continue
		}
		if len(fields) != 2 || !containerPattern.MatchString(fields[0]) || !dockerName.MatchString(fields[1]) {
			return nil, fmt.Errorf("Docker 容器列表缺少有效的完整 ID 或名称")
		}
		rows = append(rows, dockerEntry{ID: fields[0], Name: fields[1]})
	}
	return rows, nil
}

type LiveContainer struct{ ID, Name, State string }

func Containers(ctx context.Context) ([]LiveContainer, error) {
	raw, err := runDocker(ctx, []string{"--host", opsEndpoint, "ps", "-a", "--no-trunc", "--format", `{{.ID}} {{.Names}} {{.State}}{{if ( .Label "project-alpha.storage-workspace")}} internal{{end}}`}, 4)
	if err != nil {
		return nil, err
	}
	var result []LiveContainer
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 {
			result = append(result, LiveContainer{fields[0], fields[1], fields[2]})
		}
	}
	return result, nil
}

func dockerEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "DOCKER_HOST=") || strings.HasPrefix(entry, "DOCKER_CONTEXT=")
	})
}
