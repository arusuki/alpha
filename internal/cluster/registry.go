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

func (h *memberPortal) registryRequest(ctx context.Context, req registry.Request) (any, error) {
	runner := h.provision.runner
	switch req.Action {
	case "validate":
		if _, err := runner.store.InvitationPermissions(req.Invitation); err != nil {
			return nil, err
		}
		return runner.store.Schema()
	case "options":
		permissions, err := runner.store.InvitationPermissions(req.Invitation)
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
			run, err := h.provision.beginMember(ctx, id)
			if err != nil {
				return nil, err
			}
			defer h.provision.wakeProvision()
			defer h.provision.endMember(id)
			if current, err := h.Members.ResourceTokenOwner(req.Token); err != nil || current != id {
				return nil, httpapi.NewError(401, "使用者令牌已失效")
			}
			if err := h.provision.retryMemberResources(run, id, id); err != nil {
				return nil, err
			}
		}
		return h.memberResources(id)
	default:
		return nil, httpapi.NewError(404, "registry 操作不存在")
	}
}
