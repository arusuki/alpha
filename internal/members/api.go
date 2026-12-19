package members

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

type Handler struct {
	Options       func(context.Context, string, NodePermissions) (any, error)
	Reserve       func(*sql.Tx, Member) error
	Registered    func(Member)
	store         *Store
	attempts      *httpapi.AttemptLimit
	registrations platform.WorkQueue[*registration]
}

func NewHandler(db *platform.Database) *Handler {
	return &Handler{store: &Store{db}, attempts: httpapi.NewAttemptLimit(20, 1024)}
}

func (h *Handler) RegisterRegistry(ctx context.Context, req Registration, token string) (Member, error) {
	if len(token) != 64 || strings.Trim(token, "0123456789abcdef") != "" {
		return Member{}, httpapi.NewError(400, "注册资源令牌格式无效")
	}
	return h.register(ctx, req, token)
}

type registration struct {
	ctx     context.Context
	request Registration
	token   string
	member  Member
	err     error
	done    chan struct{}
}

// Direct and registry submissions share one writer. It exits when idle.
func (h *Handler) register(ctx context.Context, req Registration, token string) (Member, error) {
	job := &registration{ctx: ctx, request: req, token: token, done: make(chan struct{})}
	if h.registrations.Submit("members", job) {
		go h.processRegistrations()
	}
	<-job.done
	return job.member, job.err
}

func (h *Handler) processRegistrations() {
	for {
		job, ok := h.registrations.Next("members")
		if !ok {
			return
		}
		job.err = job.ctx.Err()
		if job.err == nil {
			if job.token == "" {
				job.member, job.err = h.store.RegisterWith(job.request, h.Reserve)
			} else {
				job.member, job.err = h.store.registerWithToken(job.request, h.Reserve, job.token)
			}
			if job.err == nil && h.Registered != nil {
				h.Registered(job.member)
			}
		}
		close(job.done)
	}
}

func IsRoute(path string) bool {
	return path == "/api/members" || strings.HasPrefix(path, "/api/members/") || path == invitationPage || strings.HasPrefix(path, invitationPage+"/")
}

func (h *Handler) checkAttempts(r *http.Request) error {
	if !h.attempts.Allow(r) {
		return httpapi.NewError(429, "认证或注册尝试过多，请在 5 分钟后重试")
	}
	return nil
}

// DispatchPublic exposes only the schema and invitation-backed registration.
// It runs after the platform Host/Origin guards, without creating a session.
func (h *Handler) DispatchPublic(w http.ResponseWriter, r *http.Request) (int, any, error) {
	// archcheck:external GET /api/members/registration-schema
	if r.Method == "GET" && r.URL.Path == httpapi.RegistrationSchemaPath {
		v, err := h.store.Schema()
		return 200, v, err
	}
	// archcheck:external POST /api/members/registration-options
	if r.Method == "POST" && r.URL.Path == "/api/members/registration-options" && h.Options != nil {
		if err := h.checkAttempts(r); err != nil {
			return 0, nil, err
		}
		var req struct {
			InvitationCode string `json:"invitation_code"`
			Username       string `json:"username"`
		}
		if err := httpapi.DecodeBody(w, r, &req); err != nil {
			return 0, nil, err
		}
		permissions, err := h.store.InvitationPermissions(req.InvitationCode)
		if err != nil {
			return 0, nil, err
		}
		value, err := h.Options(r.Context(), req.Username, permissions)
		return 200, value, err
	}
	// archcheck:external POST /api/members/register
	if r.Method == "POST" && r.URL.Path == "/api/members/register" {
		if err := h.checkAttempts(r); err != nil {
			return 0, nil, err
		}
		var req Registration
		if err := httpapi.DecodeBody(w, r, &req); err != nil {
			return 0, nil, err
		}
		v, err := h.register(r.Context(), req, "")
		if err != nil {
			return 0, nil, err
		}
		return 201, map[string]any{"resource_token": v.ResourceToken, "resource_status": "pending", "id": v.ID, "username": v.Username, "profile": v.Profile, "schema_revision": v.Schema.Revision, "created_at": v.CreatedAt}, nil
	}
	return 0, nil, platform.ErrSessionRequired
}

func (h *Handler) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	if user.Role != "admin" {
		return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
	}
	path := r.URL.Path
	if path == invitationPage || strings.HasPrefix(path, invitationPage+"/") {
		return h.invitationView(w, r, user.Username)
	}
	if path == httpapi.RegistrationSchemaPath && r.Method == "PUT" {
		var req Schema
		if err := httpapi.DecodeBody(w, r, &req); err != nil {
			return 0, nil, err
		}
		v, err := h.store.SaveSchema(req, user.Username)
		return 200, v, err
	}
	if path == "/api/members" && r.Method == "GET" {
		v, err := h.store.Members()
		return 200, map[string]any{"members": v}, err
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}
