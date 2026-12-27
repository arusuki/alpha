package cluster

import (
	"database/sql"
	"net/url"
	"strings"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/mihomo"
	"project-alpha/internal/nodecatalog"
	"project-alpha/internal/platform"
	"project-alpha/internal/registry"
)

func Initialize(tx *sql.Tx) error {
	if err := mihomo.Initialize(tx); err != nil {
		return err
	}
	if err := members.Initialize(tx); err != nil {
		return err
	}
	if err := nodecatalog.Initialize(tx); err != nil {
		return err
	}
	if err := platform.InstallInterconnect(tx, "control"); err != nil {
		return err
	}
	if err := initializeProvision(tx); err != nil {
		return err
	}
	return platform.InitializeIdentity(tx, "control")
}

type Node = nodecatalog.Node

type nodeInput struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Token      string `json:"token"`
	InternalIP string `json:"internal_ip"`
}

func (v *nodeInput) validate() error {
	if v.Kind != "worker" && v.Kind != "registry" {
		return httpapi.NewError(400, "请选择 worker 或 registry 节点类型")
	}
	if v.Kind == "worker" {
		var err error
		if v.InternalIP, err = platform.InternalIP(v.InternalIP); err != nil {
			return err
		}
	} else if v.InternalIP != "" {
		return httpapi.NewError(400, "registry 不配置计算节点内网 IP")
	}
	v.Name = strings.TrimSpace(v.Name)
	if v.Name == "" || utf8.RuneCountInString(v.Name) > 80 || strings.ContainsAny(v.Name, "\x00\r\n") {
		return httpapi.NewError(400, "节点名称需为 1–80 个字符")
	}
	u, err := url.Parse(strings.TrimSpace(v.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return httpapi.NewError(400, "节点地址需为 http(s)://主机:端口，不含路径、凭据或查询参数")
	}
	u.Path = ""
	v.URL = u.String()
	if v.Kind == "registry" {
		if _, err := registry.Endpoint(v.URL); err != nil {
			return httpapi.NewError(400, "registry 地址必须使用 HTTPS；仅本机联调允许 HTTP")
		}
	}
	if !ValidToken(v.Token) {
		return httpapi.NewError(400, "节点令牌需为 32–256 位无空白 ASCII 字符")
	}
	return nil
}
