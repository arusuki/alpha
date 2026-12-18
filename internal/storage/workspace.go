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
	"time"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type nodeWorkspace struct {
	run          dockerCommand
	lifecycle    sync.Mutex
	current      atomic.Pointer[workspaceSession]
	measurements workspaceMeasurements
}

type workspaceSession struct {
	Session string            `json:"session"`
	Expires int64             `json:"expires"`
	Targets []workspaceTarget `json:"targets"`
	Changed bool              `json:"changed"`
	digest  string
}

type workspaceRequest struct {
	Action       string `json:"action"`
	Container    string `json:"container"`
	Session      string `json:"session"`
	Source       int    `json:"source"`
	Path         string `json:"path"`
	Offset       int    `json:"offset"`
	RefreshUsage bool   `json:"refresh_usage"`
	UsageOnly    bool   `json:"usage_only"`
}

const (
	opsLifetime   = 15 * time.Minute
	sessionFormat = `{{.Id}} {{.State.Status}} {{.State.StartedAt}} {{index .Config.Labels "project-alpha.storage-workspace"}} {{index .Config.Labels "project-alpha.storage-workspace.mounts"}}`
)

// Docker owns the singleton name. A worker restart can recover its own
// session, but must never adopt or remove a different node's container.
func (node *nodeWorkspace) existing(ctx context.Context, owner string) (*workspaceSession, error) {
	out, err := node.docker(ctx, "container", "inspect", "--format", sessionFormat, opsName)
	if err != nil {
		if strings.Contains(err.Error(), "No such container") || strings.Contains(err.Error(), "No such object") {
			return nil, nil
		}
		return nil, err
	}
	fields := strings.Fields(out)
	if len(fields) != 5 || !containerPattern.MatchString(fields[0]) || fields[3] != owner || !containerPattern.MatchString(fields[4]) {
		return nil, fmt.Errorf("无法确认同名运维容器归属，已保留原容器")
	}
	started, err := time.Parse(time.RFC3339Nano, fields[2])
	if err != nil || fields[1] != "running" {
		return nil, fmt.Errorf("节点运维容器未就绪，请稍后重试")
	}
	return &workspaceSession{Session: fields[0], Expires: started.Add(opsLifetime).Unix(), digest: fields[4]}, nil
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
		case "list":
			if q.UsageOnly && (q.RefreshUsage || q.Offset != 0) {
				return 0, nil, httpapi.NewError(400, "仅查询统计时不能刷新或翻页")
			}
			return h.workspaceNode.readDirectory(r.Context(), q)
		case "open", "sync", "close":
			if q.Container != "" || q.Path != "" || q.Source != 0 || q.Offset != 0 || q.RefreshUsage || q.UsageOnly {
				return 0, nil, httpapi.NewError(400, "节点运维容器由整个节点共享，不能指定单个挂载")
			}
		default:
			return 0, nil, httpapi.NewError(400, "不支持的运维操作")
		}
	default:
		return 0, nil, httpapi.NewError(405, "请求方法无效")
	}
	return h.manageWorkspace(r.Context(), user.Username, q)
}

func (h *Handler) manageWorkspace(ctx context.Context, actor string, q workspaceRequest) (int, any, error) {
	owner, err := h.DB.CheckMode("worker")
	if err != nil {
		return 0, nil, err
	}
	node := &h.workspaceNode
	node.lifecycle.Lock()
	defer node.lifecycle.Unlock()
	existing, err := node.existing(ctx, owner)
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	if q.Action == "sync" || q.Action == "close" {
		if existing == nil || existing.Session != q.Session {
			return 0, nil, httpapi.NewError(409, "节点运维会话已改变，请重新打开")
		}
	}
	if q.Action == "close" {
		return h.stopWorkspace(ctx, actor, existing)
	}
	plan, err := node.plan(ctx)
	if err != nil {
		return 0, nil, httpapi.NewError(503, "无法读取节点容器列表："+err.Error())
	}
	node.remember(existing, plan)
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
	if existing != nil && (!existing.Changed || q.Action == "open") {
		return 200, existing, nil
	}
	args, err := plan.runArgs(owner)
	if err != nil {
		return 0, nil, httpapi.NewError(409, err.Error())
	}
	if existing != nil {
		if _, _, err := h.stopWorkspace(ctx, actor, existing); err != nil {
			return 0, nil, err
		}
	}
	out, err := node.docker(ctx, args...)
	if err != nil {
		return 0, nil, httpapi.NewError(409, "启动节点运维容器失败，请检查本机镜像 "+plan.image+" 和挂载权限："+err.Error())
	}
	id := strings.TrimSpace(out)
	if !containerPattern.MatchString(id) {
		return 0, nil, httpapi.NewError(502, "Docker 未返回运维容器完整 ID")
	}
	s := &workspaceSession{Session: id, Targets: plan.targets, Expires: time.Now().Add(opsLifetime).Unix(), digest: plan.digest}
	node.current.Store(s)
	err = platform.Audit(h.DB.SQL, actor, "storage.workspace.open", id+" / "+plan.digest)
	return 201, s, err
}

// Keep the actual mounted aliases stable until the shared container is
// rebuilt. A changed inventory must not remap a browser's source index.
func (node *nodeWorkspace) remember(s *workspaceSession, plan workspacePlan) {
	if s != nil {
		s.Changed = s.digest != plan.digest
		if !s.Changed {
			s.Targets = plan.targets
		} else if prior := node.current.Load(); prior != nil && prior.Session == s.Session {
			s.Targets = prior.Targets
		}
	}
	node.current.Store(s)
}

func (h *Handler) stopWorkspace(ctx context.Context, actor string, s *workspaceSession) (int, any, error) {
	node := &h.workspaceNode
	if _, err := node.docker(ctx, "rm", "-f", s.Session); err != nil && !strings.Contains(err.Error(), "No such container") {
		return 0, nil, httpapi.NewError(409, "关闭节点运维容器失败："+err.Error())
	}
	node.current.Store(nil)
	return 200, object{"closed": true}, platform.Audit(h.DB.SQL, actor, "storage.workspace.close", s.Session)
}

func validWorkspacePath(path string) bool {
	return path == "" || (len(path) <= 4096 && utf8.ValidString(path) && !strings.ContainsRune(path, 0) && filepath.IsLocal(path) && filepath.Clean(path) == path && path != ".")
}

func (s *workspaceSession) resolve(ctx context.Context, node *nodeWorkspace, q workspaceRequest) (string, error) {
	if s == nil || q.Session != s.Session || s.Expires <= time.Now().Unix() {
		return "", httpapi.NewError(409, "节点运维会话已改变或过期，请重新打开")
	}
	if s.Changed && len(s.Targets) == 0 {
		return "", httpapi.NewError(409, "业务容器已变化，请更新节点挂载")
	}
	if q.Offset < 0 || q.Offset > 1000000 || !validWorkspacePath(q.Path) {
		return "", httpapi.NewError(400, "目录或分页参数无效")
	}
	for _, target := range s.Targets {
		if target.ID != q.Container {
			continue
		}
		if q.Source < 0 || q.Source >= len(target.Sources) {
			return "", httpapi.NewError(400, "请选择已挂载的存储来源")
		}
		if q.UsageOnly {
			// Cached progress cannot initiate a Docker command or filesystem access.
			return target.Sources[q.Source].Alias, nil
		}
		current, err := node.inspect(ctx, []string{target.ID})
		if err != nil || target.started != current[0].started || target.Name != current[0].Name || !slices.Equal(target.Sources, current[0].Sources) {
			return "", httpapi.NewError(409, "目标容器已变化或无法核实，请更新节点挂载")
		}
		return target.Sources[q.Source].Alias, nil
	}
	return "", httpapi.NewError(400, "请选择已挂载的业务容器")
}

func (node *nodeWorkspace) readDirectory(ctx context.Context, q workspaceRequest) (int, any, error) {
	session := node.current.Load()
	alias, err := session.resolve(ctx, node, q)
	if err != nil {
		return 0, nil, err
	}
	key := measurementKey{session.Session, alias, q.Path}
	if q.UsageOnly {
		result := object{}
		node.measurements.attach(node, key, false, result)
		if result["measuring"] == true {
			delete(result, "measurement")
		}
		return 200, result, nil
	}
	out, err := node.docker(ctx, "exec", session.Session, opsHelper, "workspace-helper", "list", alias, q.Path, strconv.Itoa(q.Offset))
	if err != nil {
		return 0, nil, httpapi.NewError(409, "无法读取目录，请检查路径、权限和运维容器状态："+err.Error())
	}
	var result object
	if json.Unmarshal([]byte(out), &result) != nil || result["entries"] == nil {
		return 0, nil, httpapi.NewError(502, "运维容器返回的目录格式无效")
	}
	result["observed_at"] = platform.Now()
	node.measurements.attach(node, key, q.RefreshUsage, result)
	return 200, result, nil
}
