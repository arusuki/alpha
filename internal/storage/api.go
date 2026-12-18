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
	*Service
	views         snapshotViewCache
	workspaceNode nodeWorkspace
}

func NewHandler(db *Store, manager *Manager) *Handler {
	return &Handler{Service: NewService(db, manager), workspaceNode: nodeWorkspace{run: runDocker}}
}

var jobRoute = regexp.MustCompile(`^/api/jobs/([a-f0-9]{32})(/cancel|/view|/snapshot|/expand|/changes|/events|/overview|/containers|/owners|/container|/directory)?$`)

func (s *Handler) Dispatch(w http.ResponseWriter, r *http.Request, user platform.User) (int, any, error) {
	route, method := r.URL.Path, r.Method
	switch route {
	case "/api/jobs/workspace":
		return s.workspace(w, r, user)
	case httpapi.MemberDiskPath:
		if method == "GET" {
			result, err := s.memberDisk(r, user)
			return 200, result, err
		}
	case "/api/state":
		if method == "GET" {
			return s.scanState()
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
	case "/api/snapshot":
		if method == "GET" {
			id, err := s.DB.latest()
			if err != nil {
				return 0, nil, err
			}
			if id == nil {
				return 0, nil, httpapi.NewError(404, "还没有完成的扫描，请先在平台发起扫描")
			}
			return 0, nil, s.serveSnapshot(w, r, *id)
		}
	default:
		if match := jobRoute.FindStringSubmatch(route); match != nil {
			return s.jobRequest(w, r, user, match[1], match[2])
		}
	}
	return 0, nil, httpapi.NewError(404, "接口不存在")
}

func (s *Handler) scanState() (int, any, error) {
	db := s.DB
	jobs, err := db.jobs(platform.Now() + 1)
	if err != nil {
		return 0, nil, err
	}
	latest, err := db.latest()
	if err != nil {
		return 0, nil, err
	}
	config, err := db.config()
	if err != nil {
		return 0, nil, err
	}
	oldest, err := platform.Rows(db.SQL, "SELECT id,created_at FROM jobs WHERE trigger<>'incremental' ORDER BY created_at,id LIMIT 1")
	if err != nil {
		return 0, nil, err
	}
	var historyFloor any
	if len(oldest) > 0 {
		historyFloor = oldest[0]
	}
	var active any
	directories, err := db.directoryJobs()
	if err != nil {
		return 0, nil, err
	}
	for _, j := range append(append([]object{}, directories...), jobs...) {
		if activeStatus(j["status"].(string)) {
			active = j
			break
		}
	}
	return 200, object{"jobs": jobs, "directory_jobs": directories, "latest_id": latest, "active": active, "interval_minutes": config.Value.IntervalMinutes, "scan_mode": config.Value.ScanMode, "schedule_mode": config.Value.ScheduleMode, "schedule_times": config.Value.ScheduleTimes, "schedule_weekdays": config.Value.ScheduleWeekdays, "schedule_timezone": config.Value.ScheduleTimezone, "retain_records": config.Value.RetainRecords, "history_floor": historyFloor}, nil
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
	owners, err := db.owners()
	return 200, object{"owners": owners}, err
}

func (s *Handler) jobRequest(w http.ResponseWriter, r *http.Request, user platform.User, id, action string) (int, any, error) {
	switch r.Method {
	case "GET":
		switch action {
		case "/events":
			return 0, nil, s.streamSnapshot(w, r, id)
		case "/view":
			return s.serveSnapshotView(w, r, id)
		case "/snapshot":
			return 0, nil, s.serveSnapshot(w, r, id)
		case "/changes":
			values := r.URL.Query()["revision"]
			if len(values) != 1 {
				return 0, nil, httpapi.NewError(400, "请提供当前扫描记录版本")
			}
			revision, err := strconv.ParseInt(values[0], 10, 64)
			if err != nil || revision < 0 {
				return 0, nil, httpapi.NewError(400, "扫描记录版本无效")
			}
			changes, err := s.Changes(id, revision)
			return 200, changes, err
		case "":
			job, err := s.DB.job(id)
			return 200, job, err
		case "/overview", "/containers", "/owners", "/container", "/directory":
			return s.queryRecord(r, id, action[1:])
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

func (s *Handler) queryRecord(r *http.Request, id, operation string) (int, any, error) {
	fields := map[string]json.RawMessage{}
	for key, values := range r.URL.Query() {
		if len(values) != 1 {
			return 0, nil, httpapi.NewError(400, "查询参数不能重复")
		}
		if key == "offset" || key == "limit" {
			n, err := strconv.Atoi(values[0])
			if err != nil {
				return 0, nil, httpapi.NewError(400, "分页参数无效")
			}
			fields[key] = json.RawMessage(strconv.Itoa(n))
		} else {
			fields[key], _ = json.Marshal(values[0])
		}
	}
	result, err := s.Service.Query(id, operation, fields)
	return 200, result, err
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
