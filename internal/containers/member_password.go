package containers

import (
	"context"
	"fmt"
	"net/http"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
	"project-alpha/internal/sshkeys"
)

// A password change can succeed even when its audit write fails.
type PasswordResetResult struct {
	OK      bool     `json:"ok"`
	Updated int      `json:"updated"`
	Errors  []string `json:"errors"`
}

func (h *memberManager) resetMemberPassword(w http.ResponseWriter, r *http.Request, user platform.User, id string) (int, any, error) {
	if r.Method != "POST" {
		return 0, nil, httpapi.NewError(405, "不支持该方法")
	}
	if !sshkeys.ID.MatchString(id) {
		return 0, nil, httpapi.NewError(400, "使用者 ID 无效")
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := httpapi.DecodeBody(w, r, &req); err != nil {
		return 0, nil, err
	}
	if !validOwner(req.Username) {
		return 0, nil, httpapi.NewError(400, "使用者标识无效")
	}
	if err := httpapi.ValidateMemberPassword(req.Password); err != nil {
		return 0, nil, err
	}
	op := &operation{member: id}
	record, err := h.reserveOwner(op, req.Username)
	if err != nil {
		return containerConflict(err)
	}
	defer h.ops.done(op)
	deleted, err := platform.MemberDeleted(h.db.SQL, id, req.Username)
	if err != nil {
		return 0, nil, err
	}
	if deleted {
		return 0, nil, httpapi.NewError(409, "使用者身份不匹配或已删除")
	}
	result := PasswordResetResult{OK: true, Errors: []string{}}
	if record.ID == "" {
		return 200, result, nil
	}
	err = h.resetPassword(r.Context(), record, req.Password)
	if err == nil {
		result.Updated = 1
		err = h.db.Audit(user.Username, "container.password.reset", record.ID)
	}
	if err != nil {
		result.OK = false
		result.Errors = append(result.Errors, record.Name+" / "+record.ID+"："+err.Error())
	}
	return 200, result, nil
}

func (h *memberManager) resetPassword(ctx context.Context, record Record, password string) error {
	c, err := h.docker.verify(ctx, record)
	if err != nil {
		return err
	}
	if !c.State.Running {
		return fmt.Errorf("容器已停止，请启动后重试")
	}
	// Keep the secret out of argv, environment, Docker config and diagnostics.
	if _, err = h.docker.run(ctx, record.Endpoint, []string{"exec", "-i", "--user", "0", record.ID, "chpasswd"}, "root:"+password+"\n"); err != nil {
		return fmt.Errorf("密码设置失败，请检查容器状态后重试（密码未回显）")
	}
	return nil
}
