package storage

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func memberDirectory(query url.Values) (workspaceRequest, error) {
	q := workspaceRequest{Container: query.Get("container"), Session: query.Get("session"), Path: query.Get("path")}
	invalid := httpapi.NewError(400, "在线目录参数无效")
	for key, v := range query {
		if len(v) != 1 {
			return q, invalid
		}
		var err error
		switch key {
		case "session", "path", "container":
		case "usage":
			if v[0] != "1" {
				return q, invalid
			}
			q.Action = "usage"
		case "source":
			q.Source, err = strconv.Atoi(v[0])
		case "offset":
			q.Offset, err = strconv.Atoi(v[0])
		case "after":
			q.After = v[0]
		case "expand":
			q.Expand, err = strconv.ParseBool(v[0])
		default:
			return q, invalid
		}
		if err != nil {
			return q, invalid
		}
	}
	if len(query) > 0 && (q.Session == "" || q.Container == "" && q.Action != "usage") || !q.validRead() {
		return q, invalid
	}
	return q, nil
}

func (s *Handler) memberDisk(r *http.Request, user platform.User) (int, any, error) {
	owner, ok := strings.CutPrefix(user.Username, "member:")
	denied := httpapi.NewError(403, "只能浏览自己的运行中容器")
	if !ok || owner == "" || user.Role != "viewer" {
		return 0, nil, denied
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, nil, httpapi.NewError(400, "磁盘查询参数无效")
	}
	q, err := memberDirectory(values)
	if err != nil {
		return 0, nil, err
	}
	id, err := s.DB.OwnedContainer(r.Context(), owner)
	if err != nil {
		return 0, nil, err
	}
	if id == "" {
		if len(values) != 0 {
			return 0, nil, denied
		}
		return 200, object{"targets": []workspaceTarget{}, "filesystems": Filesystems()}, nil
	}
	if q.Container != "" && q.Container != id {
		return 0, nil, denied
	}
	status, result, err := s.memberView(r, user, q, id)
	if err != nil {
		return 0, nil, err
	}
	if q.Action == "usage" || q.After != "" {
		if _, err := s.workspaceNode.memberTarget(r.Context(), q.Session, id); err != nil {
			return 0, nil, err
		}
	}
	current, err := s.DB.OwnedContainer(r.Context(), owner)
	if err != nil {
		return 0, nil, err
	}
	if current != id {
		return 0, nil, denied
	}
	return status, result, nil
}

func (s *Handler) memberView(r *http.Request, user platform.User, q workspaceRequest, id string) (int, any, error) {
	if q.Action == "usage" {
		return s.usageQuery(r.Context(), q, id)
	}
	if q.Container == "" {
		return s.memberTargets(r, user, id)
	}
	status, v, err := s.workspaceNode.readDirectory(r.Context(), q)
	if err != nil {
		if e, ok := err.(*httpapi.Error); ok && e.Status == 400 {
			return 0, nil, e
		}
		return 0, nil, httpapi.NewError(409, "目录不可用或节点挂载已更新，请重新连接")
	}
	result := v.(object)
	if result["measurement_error"] != nil {
		result["measurement_error"] = "统计未完成，请重试或进入子目录"
	}
	return status, result, nil
}

func (node *nodeWorkspace) memberTarget(ctx context.Context, session, id string) (workspaceTarget, error) {
	current := node.current.Load()
	if current != nil && current.Session == session {
		for _, target := range current.Targets {
			if target.ID == id && target.matches(ctx, node) {
				return target, nil
			}
		}
	}
	return workspaceTarget{}, httpapi.NewError(409, "当前容器未运行或挂载已变化，请联系管理员更新节点挂载")
}

func (s *Handler) memberTargets(r *http.Request, user platform.User, id string) (int, any, error) {
	_, data, err := s.manageWorkspace(r.Context(), user.Username, workspaceRequest{Action: "open"})
	if err != nil {
		return 0, nil, httpapi.NewError(503, "在线目录暂不可用，请联系管理员检查节点挂载")
	}
	session := data.(*workspaceSession)
	target, err := s.workspaceNode.memberTarget(r.Context(), session.Session, id)
	if err != nil {
		return 0, nil, err
	}
	sources := make([]object, len(target.Sources))
	for i, source := range target.Sources {
		sources[i] = object{"destination": source.Destination}
	}
	usage, err := s.diskUsage(r.Context(), session, "", id)
	if err != nil {
		return 0, nil, err
	}
	return 200, object{
		"targets": []object{{"id": target.ID, "owner": strings.TrimPrefix(user.Username, "member:"), "sources": sources}},
		"session": session.Session, "filesystems": Filesystems(), "usage": usage,
	}, nil
}
