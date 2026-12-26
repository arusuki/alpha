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
	"net/url"
	"strings"
)

const ControlPath = "/_rootless/control"

func IsControlRead(command string) bool {
	return command == "list" || command == "bindings" || command == "status"
}

func controlTransport(socket string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
}

func ReadControl(ctx context.Context, socket, service, command string) (string, error) {
	if !IsControlRead(command) {
		return "", fmt.Errorf("未知查询命令：%s", command)
	}
	query := url.Values{"command": {command}}
	if service != "" {
		query.Set("service", service)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://rootless"+ControlPath+"?"+query.Encode(), nil)
	if err != nil {
		return "", err
	}
	transport := controlTransport(socket)
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return "", fmt.Errorf("服务管理 socket 不可用：%w", err)
	}
	return decodeControlResponse(resp, socket, service, command)
}

// RunControl sends a management command to the host service's Unix socket.
func RunControl(ctx context.Context, socket, service string, args []string) (string, error) {
	if len(args) == 0 || IsControlRead(args[0]) {
		return "", errors.New("需要写入命令")
	}
	transport := controlTransport(socket)
	defer transport.CloseIdleConnections()
	data, _ := json.Marshal(map[string]any{"args": args, "service": service})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://rootless"+ControlPath, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return "", fmt.Errorf("服务管理 socket 不可用：%w", err)
	}
	return decodeControlResponse(resp, socket, service, args[0])
}

func decodeControlResponse(resp *http.Response, socket, service, command string) (string, error) {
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
		if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusBadRequest && detail == "未知命令："+command {
			if service == "" {
				return "", fmt.Errorf("管理接口不支持 %s 命令，请检查服务版本和管理 socket %s（%d）：%s", command, socket, resp.StatusCode, detail)
			}
			return "", fmt.Errorf("服务管理接口不支持 %s 命令，请使用与主程序匹配的源码重新构建并部署 %s 服务；同时确认管理 socket %s 指向更新后的服务。已有挂载记录已保留，无需清空配置。原始错误（%d）：%s", command, service, socket, resp.StatusCode, detail)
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
