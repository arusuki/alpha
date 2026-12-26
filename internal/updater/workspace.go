package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"project-alpha/internal/platform"
)

type workspaceImage struct {
	Ref, ID string
}

var errImageMissing = errors.New("Docker 本机镜像不存在")

func imageID(ctx context.Context, run dockerCommand, endpoint, ref string) (string, error) {
	raw, err := run(ctx, endpoint, []string{"image", "inspect", "--format", "{{.Id}}", ref}, nil)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	hash, ok := strings.CutPrefix(id, "sha256:")
	if b, err := hex.DecodeString(hash); !ok || err != nil || len(b) != sha256.Size {
		return "", errors.New("invalid prepared image ID")
	}
	return id, nil
}

func prepareWorkspaceImage(ctx context.Context, run dockerCommand, inspectOnly bool, out io.Writer) (workspaceImage, error) {
	ref := platform.WorkspaceImage()
	if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\r\n") {
		return workspaceImage{}, errors.New("PROJECT_ALPHA_WORKSPACE_IMAGE 不是有效的镜像引用")
	}
	id, err := imageID(ctx, run, platform.WorkspaceEndpoint, ref)
	if !inspectOnly && errors.Is(err, errImageMissing) {
		fmt.Fprintf(out, "正在拉取节点运维镜像 %s。\n", ref)
		if _, err = run(ctx, platform.WorkspaceEndpoint, []string{"pull", ref}, nil); err != nil {
			return workspaceImage{}, fmt.Errorf("拉取节点运维镜像 %s 失败，请检查 Docker 代理或预先导入镜像：%w", ref, err)
		}
		id, err = imageID(ctx, run, platform.WorkspaceEndpoint, ref)
	}
	if err != nil {
		return workspaceImage{}, fmt.Errorf("节点运维镜像 %s 不可用（%s）：%w", ref, platform.WorkspaceEndpoint, err)
	}
	fmt.Fprintf(out, "节点运维镜像已就绪：%s (%s)\n", ref, id)
	return workspaceImage{Ref: ref, ID: id}, nil
}
