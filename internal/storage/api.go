package storage

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

// Handler exposes storage routes through the authenticated platform server.
type Handler struct {
	DB            *Store
	Manager       *Manager
	views         snapshotViewCache
	workspaceNode nodeWorkspace
}

func NewHandler(db *Store, manager *Manager) *Handler {
	return &Handler{DB: db, Manager: manager, workspaceNode: nodeWorkspace{run: runDocker}}
}

func (s *Handler) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	route, method := r.URL.Path, r.Method
	switch route {
	case httpapi.StorageWorkspacePath:
		return s.workspace(w, r, user)
	case httpapi.MemberDiskPath:
		if method == "GET" {
			result, err := s.memberDisk(r, user)
			return 200, result, err
		}
	case "/api/state":
		if method == "GET" {
			return s.scanState(r)
		}
	case "/api/jobs":
		return s.jobs(w, r, user)
	case httpapi.ScanSettingsPath:
		if user.Role != "admin" {
			return 0, nil, httpapi.NewError(403, "此操作需要管理员权限")
		}
		if method == "GET" {
			value, err := s.DB.config()
			return 200, value, err
		}
		if method == "PUT" {
			return s.updateSettings(w, r, user)
		}
	case httpapi.OwnersPath:
		if method == "PUT" {
			return s.assignOwner(w, r, user)
		}
	default:
		if match := httpapi.ScanJobRoute.FindStringSubmatch(route); match != nil {
			return s.jobRequest(w, r, user, match[1], match[2])
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

var scanIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (s *Handler) scanState(r *http.Request) (int, any, error) {
	q := r.URL.Query()
	id := q.Get("record")
	if len(q) > 0 && (len(q) != 1 || len(q["record"]) != 1 || !scanIDPattern.MatchString(id)) {
		return 0, nil, httpapi.NewError(400, "扫描记录标识无效")
	}
	db := s.DB
	latest, err := db.latest()
	if err != nil {
		return 0, nil, err
	}
	active, err := db.taskSummary("status IN ('queued','running','cancelling')")
	if err != nil {
		return 0, nil, err
	}
	config, err := db.config()
	if err != nil {
		return 0, nil, err
	}
	c := config.Value
	state := object{"latest": latest, "active": active, "interval_minutes": c.IntervalMinutes, "scan_mode": c.ScanMode, "schedule_mode": c.ScheduleMode, "schedule_times": c.ScheduleTimes, "schedule_timezone": c.ScheduleTimezone}
	if id != "" {
		head, err := db.recordRevision(id)
		if err != nil {
			return 0, nil, err
		}
		state["record_revision"] = head
		if head != nil && active["base_job_id"] != id {
			state["directory_job"], err = db.taskSummary("trigger='incremental' AND json_extract(config,'$.base_job_id')=? ORDER BY created_at DESC", id)
			if err != nil {
				return 0, nil, err
			}
		}
	}
	// The dashboard shows at most three recent scans. History is paged separately.
	state["recent"], err = db.jobSummaries(platform.Now()+1, 3)
	return 200, state, err
}

func (s *Handler) jobs(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	db := s.DB
	var err error
	if r.Method == "GET" {
		before := platform.Now() + 1
		if values, ok := r.URL.Query()["before"]; ok {
			if len(values) != 1 {
				return 0, nil, httpapi.NewError(400, "历史游标无效")
			}
			before, err = strconv.ParseFloat(values[0], 64)
			if err != nil || math.IsNaN(before) || math.IsInf(before, 0) {
				return 0, nil, httpapi.NewError(400, "历史游标无效")
			}
		}
		jobs, err := db.jobs(before)
		return 200, object{"jobs": jobs}, err
	}
	if r.Method == "POST" {
		if _, err = httpapi.RequestBody(w, r); err != nil {
			return 0, nil, err
		}
		job, err := s.Manager.Start(user.Username, "manual")
		return 202, job, err
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (s *Handler) updateSettings(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return 0, nil, err
	}
	var revision int64
	if string(value["revision"]) == "null" || json.Unmarshal(value["revision"], &revision) != nil {
		return 0, nil, httpapi.NewError(400, "缺少配置版本")
	}
	c, err := parseConfig(value["value"])
	if err != nil {
		return 0, nil, err
	}
	s.Manager.mu.Lock()
	defer s.Manager.mu.Unlock()
	result, err := s.DB.saveConfig(c, revision, user)
	return 200, result, err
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

func (s *Handler) jobRequest(w http.ResponseWriter, r *http.Request, user platform.User, id, action string) (int, any, error) {
	switch r.Method {
	case "GET":
		switch action {
		case "/view":
			return s.serveSnapshotView(w, r, id)
		case "":
			job, err := s.DB.job(id)
			return 200, job, err
		}
	case "POST":
		switch action {
		case "/expand":
			return s.expand(w, r, user, id)
		case "/cancel":
			if _, err := httpapi.RequestBody(w, r); err != nil {
				return 0, nil, err
			}
			job, err := s.Manager.Cancel(id, user.Username)
			return 200, job, err
		}
	case "DELETE":
		if action == "" {
			result, err := s.Manager.Delete(id, user.Username)
			return 200, result, err
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (s *Handler) expand(w http.ResponseWriter, r *http.Request, user platform.User, id string) (int, any, error) {
	value, err := httpapi.RequestBody(w, r)
	if err != nil {
		return 0, nil, err
	}
	var revision int64
	if (len(value) != 2 && len(value) != 3) || value["revision"] == nil || string(value["revision"]) == "null" || json.Unmarshal(value["revision"], &revision) != nil || revision < 0 || httpapi.FieldString(value, "path") == "" {
		return 0, nil, httpapi.NewError(400, "请提供目录路径和扫描记录版本")
	}
	depth := incrementalDepth
	if len(value) == 3 {
		raw, ok := value["depth"]
		if !ok || string(raw) == "null" || json.Unmarshal(raw, &depth) != nil {
			return 0, nil, httpapi.NewError(400, "每次分析深度必须为 1–32 层")
		}
	}
	job, err := s.Manager.StartIncremental(user.Username, id, httpapi.FieldString(value, "path"), revision, depth)
	return 202, job, err
}
