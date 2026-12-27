package storage

import (
	"net/http"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type Handler struct {
	db            *platform.Database
	workspaceNode nodeWorkspace
}

func NewHandler(db *platform.Database) *Handler {
	return &Handler{db: db, workspaceNode: nodeWorkspace{run: runDocker, db: db.SQL, reconcile: make(chan struct{}, 1)}}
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
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}
