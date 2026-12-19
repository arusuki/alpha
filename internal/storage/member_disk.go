package storage

import (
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
		case "refresh":
			q.Refresh, err = strconv.ParseBool(v[0])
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
	if (q.Action == "usage" && id == "") || (q.Container != "" && q.Container != id) {
		return 0, nil, denied
	}
	status, v, err := s.memberView(r, user, id, q)
	if err != nil {
		return 0, nil, err
	}
	// Opening a workspace and waiting for a page can outlive the assignment.
	current, err := s.DB.OwnedContainer(r.Context(), owner)
	if err != nil {
		return 0, nil, err
	}
	if current != id {
		return 0, nil, denied
	}
	return status, v, nil
}

func (s *Handler) memberView(r *http.Request, user platform.User, id string, q workspaceRequest) (int, any, error) {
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

func (s *Handler) memberTargets(r *http.Request, user platform.User, id string) (int, any, error) {
	result := object{"targets": []workspaceTarget{}, "filesystems": Filesystems()}

	if id == "" {
		return 200, result, nil
	}
	node := &s.workspaceNode
	if _, err := node.inspect(r.Context(), []string{id}); err != nil {
		return 0, nil, httpapi.NewError(409, "当前容器未运行或无法核实，请稍后重试")
	}
	_, data, err := s.manageWorkspace(r.Context(), user.Username, workspaceRequest{Action: "open"})
	if err != nil {
		return 0, nil, httpapi.NewError(503, "在线目录暂不可用，请联系管理员检查节点挂载")
	}
	session := data.(*workspaceSession)
	for _, target := range session.Targets {
		if target.ID != id {
			continue
		}
		sources := make([]object, len(target.Sources))
		for i, source := range target.Sources {
			sources[i] = object{"destination": source.Destination}
		}
		result["targets"] = []object{{"id": target.ID, "owner": strings.TrimPrefix(user.Username, "member:"), "sources": sources}}
		result["session"] = session.Session
		usage, err := s.diskUsage(r.Context(), session, "", id)
		if err != nil {
			return 0, nil, err
		}
		result["usage"] = usage
		return 200, result, nil
	}
	return 0, nil, httpapi.NewError(409, "当前容器尚未挂载，请联系管理员更新节点挂载")
}
