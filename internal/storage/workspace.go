package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type nodeWorkspace struct {
	run       dockerCommand
	lifecycle sync.Mutex
	current   atomic.Pointer[workspaceSession]
	indexes   workerIndexes
	cancel    context.CancelFunc
	stopped   chan struct{}
}

type workspaceSession struct {
	Session   string            `json:"session"`
	Targets   []workspaceTarget `json:"targets"`
	Changed   bool              `json:"changed"`
	digest    string
	resources []diskResource
	Usage     *usageOverview `json:"usage,omitempty"`
}

type workspaceRequest struct {
	Action    string `json:"action"`
	Container string `json:"container"`
	Session   string `json:"session"`
	Source    int    `json:"source"`
	Path      string `json:"path"`
	Offset    int    `json:"offset"`
	After     string `json:"after"`
	Expand    bool   `json:"expand"`
	Refresh   bool   `json:"refresh"`
	Interval  int    `json:"interval_minutes"`
}

const sessionFormat = `{{.Id}} {{.State.Status}} {{index .Config.Labels "project-alpha.storage-workspace"}} {{index .Config.Labels "project-alpha.storage-workspace.mounts"}}`

// Never adopt or remove another worker's container.
func (node *nodeWorkspace) existing(ctx context.Context, owner string) (*workspaceSession, error) {
	out, err := node.docker(ctx, "container", "inspect", "--format", sessionFormat, opsName)
	if err != nil {
		if strings.Contains(err.Error(), "No such container") || strings.Contains(err.Error(), "No such object") {
			return nil, nil
		}
		return nil, err
	}
	fields := strings.Fields(out)
	if len(fields) != 4 || !containerPattern.MatchString(fields[0]) || fields[2] != owner || !containerPattern.MatchString(fields[3]) {
		return nil, fmt.Errorf("无法确认同名运维容器归属，已保留原容器")
	}
	if fields[1] != "running" {
		return nil, fmt.Errorf("节点运维容器未就绪，请稍后重试")
	}
	return &workspaceSession{Session: fields[0], digest: fields[3]}, nil
}

func (h *Handler) workspace(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "仅管理员可使用节点运维容器")
	}
	var q workspaceRequest
	switch r.Method {
	case "GET":
		q.Action = "status"
	case "POST":
		if err := httpapi.DecodeBody(w, r, &q); err != nil {
			return 0, nil, err
		}
		switch q.Action {
		case "recheck":
			return h.recheck(q)
		case "poll":
			return h.configurePoll(q)
		case "usage":
			return h.usageQuery(r.Context(), q, "")
		case "list":
			if !q.validRead() {
				return 0, nil, httpapi.NewError(400, "无效的目录订阅参数")
			}
			return h.workspaceNode.readDirectory(r.Context(), q)
		case "open", "sync":
			if q.Container != "" || q.Path != "" || q.Source != 0 || q.Offset != 0 || q.Expand || q.After != "" || q.Refresh || q.Interval != 0 {
				return 0, nil, httpapi.NewError(400, "节点运维容器由整个节点共享，不能指定单个挂载")
			}
		default:
			return 0, nil, httpapi.NewError(400, "不支持的运维操作")
		}
	default:
		return 0, nil, httpapi.NewError(405, "请求方法无效")
	}
	status, result, err := h.manageWorkspace(r.Context(), user.Username, q)
	if session, ok := result.(*workspaceSession); ok && err == nil {
		owners, err := platform.ContainerOwners(h.DB.SQL)
		if err != nil {
			return 0, nil, err
		}
		view := *session
		view.Targets = slices.Clone(session.Targets)
		for i, target := range view.Targets {
			view.Targets[i].Owner = owners[target.ID]
		}
		view.Usage, err = h.diskUsage(r.Context(), session, "", "")
		if err != nil {
			return 0, nil, err
		}
		result = &view
	}
	return status, result, err
}

func (h *Handler) manageWorkspace(ctx context.Context, actor string, q workspaceRequest) (int, any, error) {
	owner, err := h.DB.CheckMode("worker")
	if err != nil {
		return 0, nil, err
	}
	node := &h.workspaceNode
	node.lifecycle.Lock()
	defer node.lifecycle.Unlock()
	if current := node.current.Load(); q.Action == "start" && current != nil && node.indexes.connected(current.Session) {
		return 200, current, nil
	}
	existing, err := node.existing(ctx, owner)
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	if q.Action == "sync" {
		if existing == nil || existing.Session != q.Session {
			return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新打开")
		}
	}
	plan, err := node.plan(ctx)
	if err != nil {
		return 0, nil, httpapi.NewError(503, "无法读取节点容器列表："+err.Error())
	}
	if existing == nil {
		if conn := node.indexes.detach(); conn != nil {
			conn.Close()
		}
		node.current.Store(nil)
	} else if node.indexes.connected(existing.Session) {
		node.remember(existing, plan)
	} else {
		return 0, nil, httpapi.NewError(409, "同名运维容器尚未退出，请稍后重试")
	}
	if q.Action == "status" {
		if existing == nil {
			available := 0
			for _, t := range plan.targets {
				if len(t.Sources) > 0 {
					available++
				}
			}
			return 200, object{"total": len(plan.targets), "available": available}, nil
		}
		return 200, object{"workspace": existing}, nil
	}
	// The first workload can populate an empty workspace without disrupting any terminal.
	if existing != nil && (!existing.Changed || q.Action != "sync" && len(existing.Targets) > 0) {
		return 200, existing, nil
	}
	interval, err := readPollInterval(h.DB.Directory)
	if err != nil {
		return 0, nil, err
	}
	if existing != nil {
		if err := h.stopWorkspace(ctx, actor, existing); err != nil {
			return 0, nil, err
		}
	}
	node.indexes.mu.Lock()
	node.indexes.interval = interval
	node.indexes.mu.Unlock()
	s, err := node.launch(ctx, owner, plan)
	if err != nil {
		return 0, nil, httpapi.NewError(409, "启动节点运维容器失败，请检查本机镜像 "+plan.image+" 和挂载权限："+err.Error())
	}
	err = platform.Audit(h.DB.SQL, actor, "storage.workspace.open", s.Session+" / "+plan.digest)
	return 201, s, err
}

// Keep the actual mounted aliases stable until the shared container is
// rebuilt. A changed inventory must not remap a browser's source index.
func (node *nodeWorkspace) remember(s *workspaceSession, plan workspacePlan) {
	s.Changed = s.digest != plan.digest
	s.resources = plan.resources
	if !s.Changed {
		s.Targets = plan.targets
	} else if prior := node.current.Load(); prior != nil && prior.Session == s.Session {
		s.Targets = prior.Targets
		s.resources = prior.resources
	}
	node.current.Store(s)
}

func (h *Handler) stopWorkspace(ctx context.Context, actor string, s *workspaceSession) error {
	node := &h.workspaceNode
	if conn := node.indexes.detach(); conn != nil {
		defer conn.Close()
	}
	if _, err := node.docker(ctx, "rm", "-f", s.Session); err != nil && !strings.Contains(err.Error(), "No such container") {
		return httpapi.NewError(409, "关闭节点运维容器失败："+err.Error())
	}
	node.current.Store(nil)
	return platform.Audit(h.DB.SQL, actor, "storage.workspace.close", s.Session)
}

func validWorkspacePath(path string) bool {
	return path == "" || (len(path) <= 4096 && utf8.ValidString(path) && !strings.ContainsRune(path, 0) && filepath.IsLocal(path) && filepath.Clean(path) == path && path != ".")
}

func (q workspaceRequest) validRead() bool {
	return q.Interval == 0 && !(q.Refresh && q.Expand) && (q.After == "" || len(q.After) < 100 && q.Offset == 0 && !q.Expand && !q.Refresh)
}

type resolvedSource struct {
	alias string
	key   mountKey
}

func (s *workspaceSession) resolve(ctx context.Context, node *nodeWorkspace, q workspaceRequest) (resolvedSource, error) {
	if s == nil || q.Session != s.Session {
		return resolvedSource{}, httpapi.NewError(409, "节点挂载已更新，请重新打开")
	}
	if s.Changed && len(s.Targets) == 0 {
		return resolvedSource{}, httpapi.NewError(409, "业务容器已变化，请更新节点挂载")
	}
	if q.Offset < 0 || q.Offset > 1000000 || !validWorkspacePath(q.Path) {
		return resolvedSource{}, httpapi.NewError(400, "目录或分页参数无效")
	}
	for _, target := range s.Targets {
		if target.ID != q.Container {
			continue
		}
		if q.Source < 0 || q.Source >= len(target.Sources) {
			return resolvedSource{}, httpapi.NewError(400, "请选择已挂载的存储来源")
		}
		src := target.Sources[q.Source]
		resolved := resolvedSource{alias: src.Alias, key: target.key(src)}
		if q.After != "" {
			return resolved, nil
		}
		current, err := node.inspect(ctx, []string{target.ID})
		if err != nil || target.started != current[0].started || target.Name != current[0].Name || !slices.Equal(target.Sources, current[0].Sources) {
			return resolvedSource{}, httpapi.NewError(409, "目标容器已变化或无法核实，请更新节点挂载")
		}
		return resolved, nil
	}
	return resolvedSource{}, httpapi.NewError(400, "请选择已挂载的业务容器")
}

func (node *nodeWorkspace) readDirectory(ctx context.Context, q workspaceRequest) (int, any, error) {
	session := node.current.Load()
	source, err := session.resolve(ctx, node, q)
	if err != nil {
		return 0, nil, err
	}
	idx := node.indexes.get(session.Session, source.key, q.After == "")
	if idx == nil {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	if q.After != "" {
		changed := idx.wait(ctx, q.Path, q.After)
		if !node.indexes.connected(session.Session) {
			return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
		}
		return 200, object{"changed": changed}, nil
	}
	cached, revision, failure := idx.page(ctx, q)
	if !node.indexes.connected(session.Session) {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	if cached != nil {
		return 200, cached, nil
	}
	out, err := node.docker(ctx, "exec", session.Session, opsHelper, "workspace-helper", "list", source.alias, q.Path, strconv.Itoa(q.Offset))
	if err != nil {
		return 0, nil, httpapi.NewError(409, "无法读取目录，请检查路径、权限和运维容器状态："+err.Error())
	}
	var result object
	if json.Unmarshal([]byte(out), &result) != nil || result["entries"] == nil {
		return 0, nil, httpapi.NewError(502, "运维容器返回的目录格式无效")
	}
	result["observed_at"] = platform.Now()
	result["revision"] = revision
	result["measuring"] = failure == ""
	if failure != "" {
		result["measurement_error"] = failure
	}
	return 200, result, nil
}
