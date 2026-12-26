package containerorigin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// RunControl sends a management command to the host service's Unix socket.
func RunControl(ctx context.Context, socket, service string, args []string) (string, error) {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	data, _ := json.Marshal(map[string]any{"args": args, "service": service})
	req, err := http.NewRequestWithContext(ctx, "POST", "http://rootless/_rootless/control", bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return "", fmt.Errorf("服务管理 socket 不可用：%w", err)
	}
	defer resp.Body.Close()
	const maxResponse = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxResponse {
		return "", errors.New("服务管理响应超过 4 MiB")
	}
	if resp.StatusCode != 200 {
		detail := strings.TrimSpace(string(raw))
		if resp.StatusCode == http.StatusBadRequest && len(args) > 0 && detail == "未知命令："+args[0] {
			return "", fmt.Errorf("服务管理接口不支持 %s 命令，请使用与主程序匹配的源码重新构建并部署 %s 服务；同时确认管理 socket %s 指向更新后的服务。已有挂载记录已保留，无需清空配置。原始错误（%d）：%s", args[0], service, socket, resp.StatusCode, detail)
		}
		return "", fmt.Errorf("服务管理请求失败（%d）：%s", resp.StatusCode, detail)
	}
	var result struct {
		Output string `json:"output"`
		Error  string `json:"error"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	if result.Error != "" {
		return result.Output, errors.New(result.Error)
	}
	return result.Output, nil
}
