package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/nodecatalog"
	"project-alpha/internal/platform"
	"project-alpha/internal/registry"
	"project-alpha/internal/updates"
)

// Node calls and release delivery share identity, transport and per-node
// retry state. Individual services do not own the shared HTTP client.
type nodeFleet struct {
	catalog   nodecatalog.Catalog
	DB        *platform.Database
	identity  string
	client    *http.Client
	transport *http.Transport

	Updates       *updates.Manager
	tokenFlights  sync.Map
	failedTokens  sync.Map
	releaseWake   chan struct{}
	releaseCancel context.CancelFunc
	releaseDone   chan struct{}
}

func authenticate(r *http.Request, n Node, user platform.User) {
	r.Header.Set("Authorization", "Bearer "+n.Token)
	r.Header.Set("X-Alpha-Node", n.ID)
	raw, _ := json.Marshal(user)
	r.Header.Set("X-Alpha-User", string(raw))
}

func (h *nodeFleet) probe(ctx context.Context, n Node) (Info, error) {
	info, err := h.nodeInfo(ctx, n)
	if err == nil && n.ID != "" && info.ID == n.ID && info.ManagementProtocol == updates.Protocol {
		_, pending := h.failedTokens.Load(n.ID)
		if pending || len(h.Updates.PendingForNode(n.ID)) > 0 {
			h.wakeReleaseDelivery()
		}
	}
	return info, err
}

func (h *nodeFleet) nodeInfo(ctx context.Context, n Node) (Info, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var info Info
	path, protocol := "/api/worker/info", Protocol
	if n.Kind == "registry" {
		path, protocol = registry.InfoPath, registry.Protocol
	}
	err := h.call(ctx, n, "GET", path, nil, platform.User{}, &info)
	if err == nil && (info.Mode != n.Kind || (info.Protocol != protocol && info.ManagementProtocol != updates.Protocol) || !identifier.MatchString(info.ID)) {
		err = httpapi.NewError(409, "目标不是支持当前协议的 "+n.Kind)
	}
	return info, err
}

func (h *nodeFleet) request(ctx context.Context, node Node, method, path string, body any, user platform.User) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		defer clear(raw)
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, node.URL+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	authenticate(req, node, user)
	if node.Kind == "registry" {
		req.Header.Set("X-Alpha-Control", h.identity)
	}
	response, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("节点连接中断，请检查地址、令牌、节点类型与服务状态")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		status := response.StatusCode
		if status == 401 || status >= 300 && status < 400 {
			status = 502
		}
		var value struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 65536)).Decode(&value)
		if value.Error == "" {
			value.Error = "节点请求失败"
		}
		return nil, httpapi.NewError(status, value.Error)
	}
	return response, nil
}

func (h *nodeFleet) call(ctx context.Context, node Node, method, path string, body any, user platform.User, out any) error {
	response, err := h.request(ctx, node, method, path, body, user)
	if err != nil {
		var apiErr *httpapi.Error
		if errors.As(err, &apiErr) {
			return err
		}
		return httpapi.NewError(502, err.Error())
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024+1))
	invalid := httpapi.NewError(502, "节点返回的数据格式无效或超出限制")
	if err != nil || len(raw) > 16*1024*1024 {
		return invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return invalid
	}
	if decoder.Decode(new(any)) != io.EOF {
		return invalid
	}
	return nil
}

func (h *nodeFleet) proxy(w http.ResponseWriter, r *http.Request, n Node, path string, user platform.User) {
	target, _ := url.Parse(n.URL)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Revoke long-running operations when the session or node changes.
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				session, err := h.DB.Session(httpapi.SessionToken(r))
				current, nodeErr := h.catalog.Get(n.ID)
				if err != nil || session.User != user || nodeErr != nil || current.URL != n.URL || current.Token != n.Token {
					cancel()
					return
				}
			}
		}
	}()
	transport := h.transport
	if strings.HasPrefix(path, "/api/containers/services/") && r.Method != "GET" {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Minute))
		transport = h.transport.Clone()
		transport.ResponseHeaderTimeout = 5*time.Minute + 10*time.Second
		defer transport.CloseIdleConnections()
	}
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme = target.Scheme
			p.Out.URL.Host = target.Host
			p.Out.URL.Path = path
			p.Out.URL.RawPath = ""
			p.Out.Host = target.Host
			// Only operational headers cross the trust boundary.
			p.Out.Header = make(http.Header)
			for _, key := range []string{"Content-Type", "Accept"} {
				if v := p.In.Header.Get(key); v != "" {
					p.Out.Header.Set(key, v)
				}
			}
			authenticate(p.Out, n, user)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if resp.StatusCode == http.StatusUnauthorized {
				return fmt.Errorf("worker authentication rejected")
			}
			resp.Header.Del("Location")
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return fmt.Errorf("worker redirect rejected")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, httpapi.NewError(502, "节点请求失败，请检查节点连接；修改操作请刷新核实结果后再重试"))
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}
