package members

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"html/template"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"project-alpha/internal/httpapi"
)

// Invitation management is a server-rendered admin view with form actions,
// not part of the JSON API. The platform applies session, admin and CSRF guards.
const invitationPage = "/admin/member-invitations"

//go:embed invitations.html
var invitationHTML string

var (
	invitationTemplate = template.Must(template.New("invitations").Parse(invitationHTML))
	invitationID       = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

func (h *Handler) invitationView(w http.ResponseWriter, r *http.Request, actor string) (int, any, error) {
	var issued Invitation
	options := r.URL.Path == invitationPage+"/select"
	switch {
	case r.Method == "GET" && (r.URL.Path == invitationPage || options):
	case r.Method == "POST" && r.URL.Path == invitationPage+"/create":
		if err := parseInvitationForm(w, r, "label", "quota", "node_permissions"); err != nil {
			return 0, nil, err
		}
		quota, err := strconv.Atoi(r.PostForm.Get("quota"))
		if err != nil {
			return 0, nil, httpapi.NewError(400, "可注册人数必须是整数")
		}
		var permissions NodePermissions
		if err := json.Unmarshal([]byte(r.PostForm.Get("node_permissions")), &permissions); err != nil {
			return 0, nil, httpapi.NewError(400, "请指定邀请码的节点权限")
		}
		issued, err = h.store.CreateInvitation(r.PostForm.Get("label"), quota, actor, permissions)
		if err != nil {
			return 0, nil, err
		}
		options = r.URL.Query().Get("view") == "select"
	case r.Method == "POST" && (r.URL.Path == invitationPage+"/update" || r.URL.Path == invitationPage+"/revoke" || r.URL.Path == invitationPage+"/delete"):
		if err := h.changeInvitation(w, r, actor); err != nil {
			return 0, nil, err
		}
	default:
		return 0, nil, httpapi.NewError(404, "页面不存在")
	}
	rows, err := h.store.Invitations()
	if err != nil {
		return 0, nil, err
	}
	view := "invitations"
	if options {
		view = "invitation-options"
	} else if err := h.resolveInvitationNodes(rows); err != nil {
		return 0, nil, err
	}
	var body bytes.Buffer
	if err = invitationTemplate.ExecuteTemplate(&body, view, struct {
		Invitations []Invitation
		Issued      Invitation
	}{rows, issued}); err != nil {
		return 0, nil, err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body.Bytes())
	return 0, nil, err
}

func parseInvitationForm(w http.ResponseWriter, r *http.Request, fields ...string) error {
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "application/x-www-form-urlencoded" {
		return httpapi.NewError(415, "请通过管理员页面提交邀请码表单")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	if err = r.ParseForm(); err != nil {
		return httpapi.NewError(400, "邀请码表单无效或过大")
	}
	for key, values := range r.PostForm {
		if len(values) != 1 || !slices.Contains(fields, key) {
			return httpapi.NewError(400, "邀请码表单字段无效")
		}
	}
	return nil
}

func (h *Handler) changeInvitation(w http.ResponseWriter, r *http.Request, actor string) error {
	fields := []string{"id"}
	if r.URL.Path == invitationPage+"/update" {
		fields = append(fields, "label")
	}
	if err := parseInvitationForm(w, r, fields...); err != nil {
		return err
	}
	id := r.PostForm.Get("id")
	if !invitationID.MatchString(id) {
		return httpapi.NewError(400, "邀请码标识无效")
	}
	switch r.URL.Path {
	case invitationPage + "/update":
		if !r.PostForm.Has("label") {
			return httpapi.NewError(400, "邀请码表单缺少备注字段")
		}
		return h.store.UpdateInvitationLabel(id, r.PostForm.Get("label"), actor)
	case invitationPage + "/revoke":
		return h.store.RevokeInvitation(id, actor)
	case invitationPage + "/delete":
		return h.store.DeleteInvitation(id, actor)
	default:
		return httpapi.NewError(404, "页面不存在")
	}
}

func (h *Handler) resolveInvitationNodes(rows []Invitation) error {
	if !slices.ContainsFunc(rows, func(i Invitation) bool { return len(i.NodePermissions.NodeIDs) > 0 }) {
		return nil
	}
	tx, err := h.store.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	workers, err := h.store.workerNames(tx)
	if err != nil {
		return err
	}
	for i := range rows {
		for _, id := range rows[i].NodePermissions.NodeIDs {
			name, found := workers[id]
			if !found {
				name = "已移除节点"
			}
			rows[i].NodeNames = append(rows[i].NodeNames, name)
		}
	}
	return nil
}
