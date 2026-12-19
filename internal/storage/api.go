package storage

import (
	"encoding/json"
	"net/http"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type Handler struct {
	db            *platform.Database
	workspaceNode nodeWorkspace
}

func NewHandler(db *platform.Database) *Handler {
	return &Handler{db: db, workspaceNode: nodeWorkspace{run: runDocker}}
}

func (s *Handler) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	switch r.URL.Path {
	case httpapi.StorageWorkspacePath:
		return s.workspace(w, r, user)
	case httpapi.MemberDiskPath:
		if r.Method == "GET" {
			return s.memberDisk(r, user)
		}
	case "/api/state":
		if r.Method == "GET" {
			return 200, object{"filesystems": Filesystems()}, nil
		}
	case httpapi.OwnersPath:
		if r.Method == "PUT" && user.Role == "admin" {
			return s.assignOwner(w, r, user)
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (s *Handler) assignOwner(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return 0, nil, err
	}
	var owner *string
	if len(value) != 2 || json.Unmarshal(value["owner"], &owner) != nil || owner == nil {
		return 0, nil, httpapi.NewError(400, "容器标识或所属用户无效")
	}
	if err := setOwner(s.db, httpapi.FieldString(value, "container_id"), *owner, user.Username); err != nil {
		return 0, nil, err
	}
	return 200, object{"ok": true}, nil
}
