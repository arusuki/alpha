package cluster

import (
	"bytes"
	"context"
	"encoding/json"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/registry"
)

// RegistryDispatch is a narrow capability boundary: no admin or arbitrary proxy API.
func (h *Control) RegistryDispatch(ctx context.Context, req registry.Request) (any, error) {
	if req.Action == "release.v1" {
		return h.releaseNotice(ctx, req.Body)
	}
	return h.accounts.registryRequest(ctx, req)
}

func (h *memberProvision) registryRequest(ctx context.Context, req registry.Request) (any, error) {
	switch req.Action {
	case "validate":
		if _, err := h.store.InvitationPermissions(req.Invitation); err != nil {
			return nil, err
		}
		return h.store.Schema()
	case "options":
		permissions, err := h.store.InvitationPermissions(req.Invitation)
		if err != nil {
			return nil, err
		}
		var input struct {
			Username string `json:"username"`
		}
		if err := json.Unmarshal(req.Body, &input); err != nil {
			return nil, httpapi.NewError(400, "使用者标识无效")
		}
		return h.Members.Options(ctx, input.Username, permissions)
	case "register":
		var registration members.Registration
		decoder := json.NewDecoder(bytes.NewReader(req.Body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&registration); err != nil {
			return nil, httpapi.NewError(400, "注册字段无效")
		}
		if registration.InvitationCode != req.Invitation {
			return nil, httpapi.NewError(400, "邀请码不匹配")
		}
		m, err := h.Members.RegisterRegistry(ctx, registration, req.Token)
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": m.ID, "username": m.Username}, nil
	case "resources", "retry":
		id, err := h.Members.ResourceTokenOwner(req.Token)
		if err != nil {
			return nil, err
		}
		if req.Action == "retry" {
			run, err := h.beginMember(ctx, id)
			if err != nil {
				return nil, err
			}
			defer h.wakeProvision()
			defer h.endMember(id)
			if current, err := h.Members.ResourceTokenOwner(req.Token); err != nil || current != id {
				return nil, httpapi.NewError(401, "使用者令牌已失效")
			}
			if err := h.submit(run, memberJob{action: retryResources, id: id, actor: id}); err != nil {
				return nil, err
			}
		}
		return h.memberResources(id)
	default:
		return nil, httpapi.NewError(404, "registry 操作不存在")
	}
}
