package storage

import (
	"context"
	"database/sql"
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
	db        *sql.DB
	reconcile chan struct{}
	run       dockerCommand
	current   atomic.Pointer[workspaceSession]
	indexes   workerIndexes

	lifecycle sync.Mutex
	busy      chan struct{}
	opCancel  context.CancelFunc
	closed    chan struct{}
	cancel    context.CancelFunc
	stopped   chan struct{}
}

type workspaceSession struct {
	engine    workspaceEngine
	Session   string
	Targets   []workspaceTarget
	Changed   bool
	digest    string
	resources []diskResource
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
func (engine workspaceEngine) existing(ctx context.Context, owner string) (*workspaceSession, error) {
	out, err := engine.docker(ctx, "container", "inspect", "--format", sessionFormat, platform.WorkspaceName)
	if err != nil {
		if strings.Contains(err.Error(), "No such container") || strings.Contains(err.Error(), "No such object") {
			return nil, nil
		}
		return nil, err
	}
	fields := strings.Fields(out)
	if len(fields) != 4 || !containerPattern.MatchString(fields[0]) || fields[2] != owner || !containerPattern.MatchString(fields[3]) {
		return nil, fmt.Errorf("无法确认同名采集容器归属，已保留原容器")
	}
	if fields[1] != "running" {
		return nil, fmt.Errorf("节点采集容器未就绪，请稍后重试")
	}
	return &workspaceSession{engine: engine, Session: fields[0], digest: fields[3]}, nil
}

func (h *Handler) workspace(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "仅管理员可使用节点采集容器")
	}
	if r.Method != "POST" {
		return 0, nil, httpapi.NewError(405, "请求方法无效")
	}
	var q workspaceRequest
	if err := httpapi.DecodeBody(w, r, &q); err != nil {
		return 0, nil, err
	}
	switch q.Action {
	case "recheck":
		return h.recheck(q)
	case "poll":
		return h.configurePoll(r.Context(), user.Username, q)
	case "usage":
		return h.usageQuery(r.Context(), q, "")
	case "list":
		if !q.validRead() {
			return 0, nil, httpapi.NewError(400, "无效的目录订阅参数")
		}
		return h.workspaceNode.readDirectory(r.Context(), q)
	case "open", "sync":
		if q.Container != "" || q.Path != "" || q.Source != 0 || q.Offset != 0 || q.Expand || q.After != "" || q.Refresh || q.Interval != 0 {
			return 0, nil, httpapi.NewError(400, "节点采集容器由整个节点共享，不能指定单个挂载")
		}
	default:
		return 0, nil, httpapi.NewError(400, "不支持的存储操作")
	}
	status, session, err := h.manageWorkspace(r.Context(), user.Username, q)
	if err != nil {
		return 0, nil, err
	}
	usage, owners, err := h.diskUsage(r.Context(), session, "", "")
	if err != nil {
		return 0, nil, err
	}
	targets := slices.Clone(session.Targets)
	for i, target := range targets {
		targets[i].Owner = owners[target.ID]
	}
	return status, object{
		"session": session.Session, "changed": session.Changed, "targets": targets, "usage": usage,
	}, nil
}

func (h *Handler) manageWorkspace(ctx context.Context, actor string, q workspaceRequest) (int, *workspaceSession, error) {
	node := &h.workspaceNode
	ctx, err := node.acquireLifecycle(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer node.releaseLifecycle()
	owner, err := h.db.CheckMode("worker")
	if err != nil {
		return 0, nil, err
	}
	engine, err := h.bindWorkspace(ctx, actor)
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	if current := node.current.Load(); q.Action == "start" && current != nil && node.indexes.connected(current.Session) {
		return 200, current, nil
	}
	existing, err := engine.existing(ctx, owner)
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	if q.Action == "sync" && (existing == nil || existing.Session != q.Session) {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新打开")
	}
	plan, err := engine.plan(ctx, h.db.Directory)
	if err != nil {
		return 0, nil, httpapi.NewError(503, "无法读取节点容器列表："+err.Error())
	}
	if existing == nil {
		if conn := node.indexes.lostHelper(); conn != nil {
			conn.Close()
		}
		node.current.Store(nil)
	} else if node.indexes.connected(existing.Session) {
		node.remember(existing, plan)
	} else {
		return 0, nil, httpapi.NewError(409, "同名采集容器尚未退出，请稍后重试")
	}
	if existing != nil {
		empty := len(existing.Targets) == 0 && len(existing.resources) == 0
		if !existing.Changed || q.Action != "sync" && !empty {
			return 200, existing, nil
		}
	}
	interval, err := readPollInterval(h.db.Directory)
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
	node.indexes.tracking = node.indexes.tracking || plan.autostart
	node.indexes.mu.Unlock()
	s, err := node.launch(ctx, owner, plan)
	if err != nil {
		return 0, nil, httpapi.NewError(409, "启动节点采集容器失败，请检查本机镜像 "+plan.image+" 和挂载权限："+err.Error())
	}
	err = h.db.Audit(actor, "storage.workspace.open", s.Session+" / "+plan.digest)
	return 201, s, err
}

// Keep the actual mounted aliases stable until the shared container is
// rebuilt. A changed inventory must not remap a browser's source index.
func (node *nodeWorkspace) remember(s *workspaceSession, plan workspacePlan) {
	s.Changed = s.digest != plan.digest
	if !s.Changed {
		s.Targets = plan.targets
		s.resources = plan.resources
	} else if prior := node.current.Load(); prior != nil && prior.Session == s.Session {
		s.Targets = prior.Targets
		s.resources = prior.resources
	}
	node.current.Store(s)
}

func (h *Handler) stopWorkspace(ctx context.Context, actor string, s *workspaceSession) error {
	node := &h.workspaceNode
	node.current.Store(nil)
	if conn := node.indexes.detach(); conn != nil {
		defer conn.Close()
	}
	if err := s.engine.remove(ctx, s.Session); err != nil && !strings.Contains(err.Error(), "No such container") {
		return httpapi.NewError(409, "关闭节点采集容器失败："+err.Error())
	}
	return h.db.Audit(actor, "storage.workspace.close", s.Session)
}

const browserPathLimit = 4096

func validWorkspacePath(path string) bool {
	return len(path) <= browserPathLimit && utf8.ValidString(path) && validRelativePath(path)
}

func validRelativePath(path string) bool {
	return path == "" || (!strings.ContainsRune(path, 0) && filepath.IsLocal(path) && filepath.Clean(path) == path && path != ".")
}

func (q workspaceRequest) validRead() bool {
	return q.Interval == 0 && !(q.Refresh && q.Expand) && (q.After == "" || len(q.After) < 100 && q.Offset == 0 && !q.Expand && !q.Refresh)
}

type resolvedSource struct {
	alias string
	key   mountKey
}

func (target workspaceTarget) matches(ctx context.Context, engine workspaceEngine) bool {
	current, err := engine.inspectTargets(ctx, []string{target.ID}, false)
	return err == nil && target.started == current[0].started && target.Name == current[0].Name && slices.Equal(target.Sources, current[0].Sources)
}

func (s *workspaceSession) resolve(ctx context.Context, q workspaceRequest) (resolvedSource, error) {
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
		resolved := resolvedSource{alias: src.alias, key: target.key(src)}
		if q.After != "" {
			return resolved, nil
		}
		if !target.matches(ctx, s.engine) {
			return resolvedSource{}, httpapi.NewError(409, "目标容器已变化或无法核实，请更新节点挂载")
		}
		return resolved, nil
	}
	return resolvedSource{}, httpapi.NewError(400, "请选择已挂载的业务容器")
}

func (node *nodeWorkspace) readDirectory(ctx context.Context, q workspaceRequest) (int, object, error) {
	session := node.current.Load()
	source, err := session.resolve(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	idx := node.indexes.get(session.Session, source.key, q.After == "")
	if idx == nil {
		return 0, nil, httpapi.NewError(409, "节点挂载已更新，请重新连接")
	}
	if q.After != "" {
		changed := idx.wait(ctx, q.Path, q.After)
		if err := session.check(ctx); err != nil {
			return 0, nil, err
		}
		return 200, object{"changed": changed}, nil
	}
	cached, revision, failure := idx.page(ctx, q)
	if err := session.check(ctx); err != nil {
		return 0, nil, err
	}
	if cached != nil {
		return 200, cached, nil
	}
	out, err := session.engine.docker(ctx, "exec", session.Session, opsHelper, "workspace-helper", "list", source.alias, q.Path, strconv.Itoa(q.Offset))
	if err != nil {
		return 0, nil, httpapi.NewError(409, "无法读取目录，请检查路径、权限和采集容器状态："+err.Error())
	}
	if err := session.check(ctx); err != nil {
		return 0, nil, err
	}
	var result object
	if json.Unmarshal([]byte(out), &result) != nil || result["entries"] == nil {
		return 0, nil, httpapi.NewError(502, "采集容器返回的目录格式无效")
	}
	result["observed_at"] = platform.Now()
	result["revision"] = revision
	result["measuring"] = failure == ""
	if failure != "" {
		result["measurement_error"] = failure
	}
	return 200, result, nil
}
