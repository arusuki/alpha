package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"project-alpha/internal/platform"
)

type object = map[string]any

var containerPattern = regexp.MustCompile("^[a-f0-9]{64}$")

type dockerCommand func(context.Context, []string, int) (string, error)

func runDocker(ctx context.Context, args []string, timeout int) (string, error) {
	if len(args) < 3 || args[0] != "--host" || args[1] == "" {
		return "", errors.New("未指定 Docker 端点或操作")
	}
	action := args[2]
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = platform.DockerEnv()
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
		return "", fmt.Errorf("docker %s: %w", action, ctx.Err())
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "", &platform.MissingExecutable{Hint: platform.MissingDockerCLI, Err: err}
	}
	if err != nil {
		return "", fmt.Errorf("docker %s 失败：%w：%s", action, err, strings.TrimSpace(stderr.String()))
	}
	return string(output), nil
}

type LiveContainer struct{ ID, Name, State string }

const inventoryFormat = "{{.ID}} {{.Names}} {{.State}}" + `{{if .Label "project-alpha.storage-workspace"}} internal{{end}}`

func Containers(ctx context.Context, endpoint string) ([]LiveContainer, error) {
	return dockerInventory(ctx, endpoint, runDocker, 4)
}

func dockerInventory(ctx context.Context, endpoint string, run dockerCommand, timeout int) ([]LiveContainer, error) {
	raw, err := run(ctx, []string{"--host", endpoint, "ps", "--all", "--no-trunc", "--format", inventoryFormat}, timeout)
	if err != nil {
		return nil, err
	}
	var rows []LiveContainer
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || len(fields) == 4 && fields[3] == "internal" {
			continue
		}
		if len(fields) != 3 || !containerPattern.MatchString(fields[0]) || !dockerName.MatchString(fields[1]) {
			return nil, fmt.Errorf("Docker 容器列表缺少有效的完整 ID、名称或状态")
		}
		rows = append(rows, LiveContainer{ID: fields[0], Name: fields[1], State: fields[2]})
	}
	return rows, nil
}
