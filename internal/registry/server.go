package registry

import (
	"bytes"
	"crypto/hmac"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"project-alpha/internal/credentials"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/mihomo"
	"project-alpha/internal/platform"
	"project-alpha/internal/updates"

	web "project-alpha/dist"
)

//go:embed page.html app.js style.css guide/*.jpg guide/*.png
var assets embed.FS

var (
	page         = template.Must(template.ParseFS(assets, "page.html"))
	passPattern  = regexp.MustCompile(`^[A-Za-z0-9]{8}$`)
	entryPattern = regexp.MustCompile(`^/registry/([A-Za-z0-9]{8})/([a-f0-9]{48})(/.*)?$`)
)

func ValidPass(pass string) bool { return passPattern.MatchString(pass) }

type session struct {
	Hash, CSRF, Token, Schema, Registration string
	Registered                              bool
	Expires                                 float64
}
type Server struct {
	Mihomo        *mihomo.Manager
	DB            *platform.Database
	Hub           *Hub
	Pass          string
	Secure        bool
	hosts         map[string]bool
	validateLimit *httpapi.AttemptLimit
	optionsLimit  *httpapi.AttemptLimit
	registerLimit *httpapi.AttemptLimit
	retryLimit    *httpapi.AttemptLimit
	streams       *progressStreams
}

func NewServer(db *platform.Database, pass, token string, hosts []string, secure bool) *Server {
	s := &Server{
		DB: db, Hub: &Hub{DB: db, Token: token, Pass: pass, closed: make(chan struct{})}, Pass: pass, Secure: secure,
		hosts: map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}, streams: newProgressStreams(),
		validateLimit: httpapi.NewAttemptLimit(60, 4096),
		optionsLimit:  httpapi.NewAttemptLimit(60, 4096),
		registerLimit: httpapi.NewAttemptLimit(60, 4096),
		retryLimit:    httpapi.NewAttemptLimit(60, 4096),
	}
	for _, host := range hosts {
		s.hosts[strings.ToLower(host)] = true
	}
	return s
}

func (s *Server) session(r *http.Request, invitation string) (*session, error) {
	cookie, err := r.Cookie("alpha_registry")
	if err != nil || len(cookie.Value) != 64 {
		return nil, sql.ErrNoRows
	}
	v := &session{Hash: digest(cookie.Value)}
	err = s.DB.SQL.QueryRow(`SELECT csrf,resource_token,schema_json,registration,registered,expires_at FROM registry_sessions WHERE token_hash=? AND invitation_hash=? AND expires_at>?`, v.Hash, digest(invitation), platform.Now()).Scan(&v.CSRF, &v.Token, &v.Schema, &v.Registration, &v.Registered, &v.Expires)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Server) createSession(w http.ResponseWriter, base, invitation string, schema json.RawMessage) (*session, error) {
	value := platform.RandomHex(32)
	v := &session{Hash: digest(value), CSRF: platform.RandomHex(32), Token: platform.RandomHex(32), Schema: string(schema), Expires: platform.Now() + 7*86400}
	err := s.DB.Transaction(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM registry_sessions WHERE expires_at<=?", platform.Now()); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM registry_sessions").Scan(&count); err != nil {
			return err
		}
		if count >= 4096 {
			return httpapi.NewError(503, "注册会话已满，请稍后重试")
		}
		_, err := tx.Exec("INSERT INTO registry_sessions(token_hash,invitation_hash,csrf,resource_token,schema_json,expires_at) VALUES(?,?,?,?,?,?)", v.Hash, digest(invitation), v.CSRF, v.Token, v.Schema, v.Expires)
		return err
	})
	if err != nil {
		return nil, err
	}
	http.SetCookie(w, &http.Cookie{Name: "alpha_registry", Value: value, Path: base, MaxAge: 7 * 86400, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.Secure})
	return v, nil
}

func writeError(w http.ResponseWriter, err error) {
	status, message := 500, "注册服务内部错误，请联系管理员"
	var api *httpapi.Error
	if errors.As(err, &api) {
		status, message = api.Status, api.Message
	}
	httpapi.WriteJSON(w, status, map[string]string{"error": message})
}

func (s *Server) boundControl(r *http.Request) bool {
	var bound string
	if err := s.DB.SQL.QueryRow("SELECT control_id FROM registry_control WHERE id=1").Scan(&bound); err != nil || bound == "" || r.Header.Get("X-Alpha-Control") != bound {
		return false
	}
	id, err := s.DB.CheckMode("registry")
	return err == nil && r.Header.Get("X-Alpha-Node") == id && s.Hub.Token != "" && hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.Hub.Token))
}

func (s *Server) management(w http.ResponseWriter, r *http.Request) (int, any, error) {
	// archcheck:external POST /api/webhooks/github
	if r.URL.Path == updates.WebhookPath {
		return s.Hub.Updates.Webhook(w, r)
	}
	if !s.boundControl(r) {
		return 0, nil, httpapi.NewError(401, "管理接口仅允许已绑定的 control")
	}
	if strings.HasPrefix(r.URL.Path, mihomo.Path+"/") {
		var user platform.User
		if json.Unmarshal([]byte(r.Header.Get("X-Alpha-User")), &user) != nil || user.Role != "admin" {
			return 0, nil, httpapi.NewError(401, "代理管理仅允许已绑定的 control 管理员")
		}
		if s.Mihomo == nil {
			return 0, nil, httpapi.NewError(503, "代理管理未就绪")
		}
		return s.Mihomo.Dispatch(w, r)
	}
	return s.Hub.Updates.Dispatch(w, r)
}

const registrationSession = "/api/session"

func validAction(action, method string) bool {
	switch action {
	case "", "/", "/app.js", "/clipboard.js", "/style.css", "/guide/tailscale-shared-machine.jpg", "/guide/clash-settings.png", "/guide/clash-bypass.png", registrationSession, "/api/events":
		return method == "GET"
	case "/api/register", "/api/retry", "/api/options":
		return method == "POST"
	}
	return false
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := url.Parse("//" + r.Host)
	if err != nil || host.User != nil || host.Path != "" || !s.hosts[strings.ToLower(host.Hostname())] || r.URL.RawQuery != "" || r.URL.RawPath != "" {
		panic(http.ErrAbortHandler)
	}
	path := r.URL.Path
	if path == LinkPath || path == InfoPath {
		s.Hub.ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(path, mihomo.Path+"/") || s.Hub.Updates != nil && (path == updates.WebhookPath || strings.HasPrefix(path, updates.Path+"/")) {
		w.Header().Set("Cache-Control", "no-store")
		status, value, err := s.management(w, r)
		if err != nil {
			writeError(w, err)
		} else {
			httpapi.WriteJSON(w, status, value)
		}
		return
	}
	match := entryPattern.FindStringSubmatch(path)
	if match == nil || !hmac.Equal([]byte(match[1]), []byte(s.Pass)) || !validAction(match[3], r.Method) {
		panic(http.ErrAbortHandler)
	}
	s.serveEntry(w, r, "/registry/"+match[1]+"/"+match[2], match[2], match[3])
}

func (s *Server) serveEntry(w http.ResponseWriter, r *http.Request, base, invitation, action string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" && action != "" && action != "/" {
		panic(http.ErrAbortHandler)
	}
	if r.Method == "POST" {
		origin, e := url.Parse(r.Header.Get("Origin"))
		if e != nil || origin.Host != r.Host || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || (origin.Scheme != "http" && origin.Scheme != "https") {
			panic(http.ErrAbortHandler)
		}
	}
	v, err := s.session(r, invitation)
	if err != nil && err != sql.ErrNoRows {
		writeError(w, err)
		return
	}
	if action == "" || action == "/" {
		s.servePage(w, r, base, invitation, v)
		return
	}
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	if r.Method == "POST" && !hmac.Equal([]byte(r.Header.Get("X-CSRF-Token")), []byte(v.CSRF)) {
		panic(http.ErrAbortHandler)
	}
	s.serveAction(w, r, v, invitation, action)
}

func (s *Server) servePage(w http.ResponseWriter, r *http.Request, base, invitation string, v *session) {
	var err error
	if v == nil || (!v.Registered && v.Registration == "") {
		if !s.validateLimit.Allow(r) {
			panic(http.ErrAbortHandler)
		}
		schema, e := s.Hub.Call(r.Context(), Request{Action: "validate", Invitation: invitation})
		if e != nil {
			var api *httpapi.Error
			if errors.As(e, &api) && api.Status == 400 {
				panic(http.ErrAbortHandler)
			}
			writeError(w, e)
			return
		}
		if v == nil {
			_, err = s.createSession(w, base, invitation, schema)
		} else {
			_, err = s.DB.SQL.Exec("UPDATE registry_sessions SET schema_json=? WHERE token_hash=?", string(schema), v.Hash)
		}
		if err != nil {
			writeError(w, err)
			return
		}
	}
	var body bytes.Buffer
	if err = page.Execute(&body, struct{ Base string }{base}); err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body.Bytes())
}

func (s *Server) serveAction(w http.ResponseWriter, r *http.Request, v *session, invitation, action string) {
	switch action {
	case "/clipboard.js":
		body, err := web.Assets.ReadFile("clipboard.js")
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Write(body)
	case "/app.js", "/style.css", "/guide/tailscale-shared-machine.jpg", "/guide/clash-settings.png", "/guide/clash-bypass.png":
		body, err := assets.ReadFile(strings.TrimPrefix(action, "/"))
		if err != nil {
			writeError(w, err)
			return
		}
		typ := "text/javascript; charset=utf-8"
		if action == "/style.css" {
			typ = "text/css; charset=utf-8"
		} else if action == "/guide/tailscale-shared-machine.jpg" {
			typ = "image/jpeg"
		} else if strings.HasSuffix(action, ".png") {
			typ = "image/png"
		}
		w.Header().Set("Content-Type", typ)
		w.Write(body)
	case registrationSession:
		value := map[string]any{"schema": json.RawMessage(v.Schema), "csrf": v.CSRF, "submitted": v.Registered || v.Registration != "", "registered": v.Registered}
		httpapi.WriteJSON(w, 200, value)
	case "/api/options":
		if !s.optionsLimit.Allow(r) {
			writeError(w, httpapi.NewError(429, "请求过多，请稍后重试"))
			return
		}
		var input struct {
			Username string `json:"username"`
		}
		if err := httpapi.DecodeBody(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		body, _ := json.Marshal(input)
		value, err := s.Hub.Call(r.Context(), Request{Action: "options", Invitation: invitation, Body: body})
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, 200, value)
	case "/api/register":
		if !s.registerLimit.Allow(r) {
			writeError(w, httpapi.NewError(429, "请求过多，请在 5 分钟后重试"))
			return
		}
		if err := s.register(w, r, v, invitation); err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, 200, map[string]any{"ok": true})
	case "/api/retry":
		if !v.Registered || !s.retryLimit.Allow(r) {
			writeError(w, httpapi.NewError(409, "请等待当前注册完成后再重试资源分配"))
			return
		}
		_, err := s.Hub.Call(r.Context(), Request{Action: "retry", Token: v.Token})
		if err != nil {
			writeError(w, err)
			return
		}
		s.streams.refresh(v.Token)
		httpapi.WriteJSON(w, 200, map[string]bool{"ok": true})
	case "/api/events":
		if !v.Registered {
			writeError(w, httpapi.NewError(409, "请先提交注册"))
			return
		}
		s.events(w, r, v)
	}
}

func registrationStorageError() error {
	return httpapi.NewError(500, "注册内容密钥或密文不可用；请恢复数据目录中的 registry-registration.key（权限须为 0600）及原密文，或使用新数据目录")
}

func (s *Server) saveRegistration(w http.ResponseWriter, r *http.Request, v *session) error {
	var req httpapi.Registration
	err := httpapi.DecodeBody(w, r, &req)
	var api *httpapi.Error
	if err != nil && (!errors.As(err, &api) || api.Status != 400) {
		return err
	}
	if err != nil || req.InvitationCode != "" {
		return httpapi.NewError(400, "注册字段无效；邀请码由入口提供")
	}
	if err := httpapi.ValidateMemberPassword(req.Password); err != nil {
		return err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	defer clear(body)
	var loaded string
	var registered bool
	// Persist the encrypted request atomically; never replace a missing key
	// while another registration still needs it for recovery.
	err = s.DB.Transaction(func(tx *sql.Tx) error {
		var pending bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM registry_sessions WHERE registered=0 AND registration<>'')").Scan(&pending); err != nil {
			return err
		}
		encrypted, err := credentials.Encrypt(s.DB.Directory, "registry-registration.key", "registry.registration/"+v.Hash, string(body), pending)
		if err != nil {
			return registrationStorageError()
		}
		if _, err = tx.Exec("UPDATE registry_sessions SET registration=? WHERE token_hash=? AND registration='' AND registered=0", encrypted, v.Hash); err != nil {
			return err
		}
		return tx.QueryRow("SELECT registration,registered FROM registry_sessions WHERE token_hash=?", v.Hash).Scan(&loaded, &registered)
	})
	if err != nil {
		return err
	}
	v.Registration, v.Registered = loaded, registered
	return nil
}

func (s *Server) register(w http.ResponseWriter, r *http.Request, v *session, invitation string) error {
	if v.Registered || v.Registration != "" {
		if _, err := httpapi.RequestBody(w, r); err != nil {
			return err
		}
	} else if err := s.saveRegistration(w, r, v); err != nil {
		return err
	}
	if v.Registered {
		return nil
	}
	// The invitation stays in the entry URL; only its digest is persisted here.
	var registration httpapi.Registration
	plaintext, err := credentials.Decrypt(s.DB.Directory, "registry-registration.key", "registry.registration/"+v.Hash, v.Registration)
	if err != nil {
		return registrationStorageError()
	}
	saved := []byte(plaintext)
	defer clear(saved)
	if err = json.Unmarshal(saved, &registration); err != nil {
		return err
	}
	registration.InvitationCode = invitation
	body, err := json.Marshal(registration)
	if err != nil {
		return err
	}
	defer clear(body)
	_, err = s.Hub.Call(r.Context(), Request{Action: "register", Invitation: invitation, Token: v.Token, Body: body})
	if err != nil {
		var api *httpapi.Error
		if errors.As(err, &api) && api.Status >= 400 && api.Status < 500 {
			_, clearErr := s.DB.SQL.Exec("UPDATE registry_sessions SET registration='' WHERE token_hash=? AND registered=0 AND registration=?", v.Hash, v.Registration)
			if clearErr != nil {
				return clearErr
			}
		}
		return err
	}
	_, err = s.DB.SQL.Exec("UPDATE registry_sessions SET registered=1,registration='' WHERE token_hash=?", v.Hash)
	return err
}

func (s *Server) events(w http.ResponseWriter, r *http.Request, v *session) {
	lifetime := time.Duration((v.Expires - platform.Now()) * float64(time.Second))
	if lifetime <= 0 {
		return
	}
	frames := s.streams.subscribe(s.Hub, v.Token)
	if frames == nil {
		writeError(w, httpapi.NewError(503, "进度连接已满，请稍后重试"))
		return
	}
	defer s.streams.unsubscribe(v.Token, frames)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	expires := time.NewTimer(lifetime)
	defer expires.Stop()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		var frame []byte
		select {
		case <-r.Context().Done():
			return
		case <-s.Hub.closed:
			return
		case <-expires.C:
			return
		case frame = <-frames:
		case <-keepalive.C:
			frame = []byte(": waiting\n\n")
		}
		if platform.Now() >= v.Expires {
			return
		}
		controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := w.Write(frame); err != nil {
			return
		}
		if err := controller.Flush(); err != nil {
			return
		}
		controller.SetWriteDeadline(time.Time{})
	}
}
