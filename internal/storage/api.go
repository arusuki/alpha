package storage

import (
	"encoding/json"
	"net/http"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type Handler struct {
	DB            *Store
	workspaceNode nodeWorkspace
}

func NewHandler(db *Store) *Handler {
	return &Handler{DB: db, workspaceNode: nodeWorkspace{run: runDocker}}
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
			return 200, object{"filesystems": Filesystems(), "observed_at": platform.Now()}, nil
		}
	case httpapi.OwnersPath:
		if r.Method == "PUT" && user.Role == "admin" {
			return s.assignOwner(w, r, user)
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (s *Handler) assignOwner(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	db := s.DB
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return 0, nil, err
	}
	var owner string
	if json.Unmarshal(value["owner"], &owner) != nil || string(value["owner"]) == "null" {
		return 0, nil, httpapi.NewError(400, "容器标识或所属用户无效")
	}
	if err = db.setOwner(httpapi.FieldString(value, "container_id"), owner, user.Username); err != nil {
		return 0, nil, err
	}
	return 200, object{"ok": true}, nil
}
