package platform

import (
	"bytes"
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"project-alpha/internal/testutil"

	web "project-alpha/dist"
)

func TestEmbeddedBrowserAssets(t *testing.T) {
	db, err := OpenDatabase(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	server := NewServer(db, nil, web.Assets, nil, false)

	entries, err := web.Assets.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Run(entry.Name(), func(t *testing.T) {
			path := "/" + entry.Name()
			if entry.Name() == "index.html" {
				path = "/"
			}
			if entry.Name() == "status.html" {
				path = "/status/alice"
			}
			request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("GET %s: status %d, body %s", path, response.Code, response.Body.String())
			}
			if !strings.Contains(response.Header().Get("Content-Security-Policy"), "worker-src 'self'") {
				t.Fatal("browser worker blocked by CSP")
			}
			if got, want := response.Header().Get("Content-Type"), mime.TypeByExtension(filepath.Ext(entry.Name())); got != want {
				t.Fatalf("GET %s: Content-Type %q, want %q", path, got, want)
			}
			body, err := web.Assets.ReadFile(entry.Name())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(response.Body.Bytes(), body) {
				t.Fatalf("GET %s: response differs from embedded asset", path)
			}
		})
	}
}

func TestDirectControlAccessUsesAllowedHosts(t *testing.T) {
	db, err := OpenDatabase(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	client := &testutil.Client{T: t, Handler: NewServer(db, nil, nil, []string{"10.0.0.1", "fd7a:115c:a1e0::1", "control.example"}, false)}
	for _, host := range []string{"127.0.0.1:8765", "10.0.0.1:8765", "[FD7A:115C:A1E0::1]:8443", "control.example"} {
		client.Expect(200, "GET", "/api/session", nil, map[string]string{"Host": host})
	}
	for _, host := range []string{"10.0.0.2:8765", "[fd7a:115c:a1e0::2]:8765", "other.example"} {
		client.Expect(403, "GET", "/api/session", nil, map[string]string{"Host": host})
	}
}

type failedAssetList struct{ fstest.MapFS }

func (f failedAssetList) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, _ := f.MapFS.ReadDir(name)
	return entries, fs.ErrPermission
}

func TestAssetRoutes(t *testing.T) {
	assets := fstest.MapFS{
		"index.html": {}, "status.html": {}, "new.js": {}, "new.css": {},
		"other.html": {}, "private.go": {}, "nested/app.js": {},
		"directory.js": {Mode: fs.ModeDir}, "link.css": {Mode: fs.ModeSymlink},
	}
	s := NewServer(nil, nil, assets, nil, false)
	assets["late.js"] = &fstest.MapFile{}
	for path, want := range map[string]string{
		"/": "index.html", "/nodes/" + strings.Repeat("f", 32) + "/": "index.html",
		"/status/alice/": "status.html", "/new.js": "new.js", "/new.css": "new.css",
		"/index.html": "", "/status.html": "", "/other.html": "", "/private.go": "",
		"/nested/app.js": "", "/directory.js": "", "/link.css": "", "/late.js": "",
		"/nodes/no/": "", "/status/a": "",
	} {
		if got := s.assetName(path); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
	for _, files := range []fs.ReadFileFS{nil, failedAssetList{assets}} {
		server := NewServer(nil, nil, files, nil, false)
		if server.assetName("/") != "" || server.assetName("/new.js") != "" || server.assetName("/status/alice") != "" {
			t.Fatal("served assets from missing or partial directory listing")
		}
	}
}

func TestShareEntranceBeforeAllowedHostAndAssets(t *testing.T) {
	s := NewServer(nil, nil, fstest.MapFS{"index.html": {}, "status.html": {}}, nil, false)
	s.ShareEntrance = func(host, port string) (bool, error) {
		if host != "127.0.0.1" || port != "8080" {
			t.Fatalf("unexpected host %q port %q", host, port)
		}
		return true, nil
	}
	for path, status := range map[string]int{"/": 403, "/status/alice": 200} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:8080"+path, nil))
		if w.Code != status {
			t.Errorf("%s: got %d want %d", path, w.Code, status)
		}
	}
	want := errors.New("lookup failed")
	s.ShareEntrance = func(string, string) (bool, error) { return false, want }
	if err := s.guard(httptest.NewRequest("GET", "http://127.0.0.1/", nil)); !errors.Is(err, want) {
		t.Fatal(err)
	}
}

func TestSuccessfulLoginResetsAttemptLimit(t *testing.T) {
	db, err := OpenDatabase(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	client := &testutil.Client{T: t, Handler: NewServer(db, nil, nil, nil, false)}
	client.Login(true, "operator", "A-test-password-123")
	for range 9 {
		client.Expect(400, "POST", "/api/login", nil, nil)
	}
	client.Login(false, "operator", "A-test-password-123")
	for range 10 {
		client.Expect(400, "POST", "/api/login", nil, nil)
	}
	client.Expect(429, "POST", "/api/login", nil, nil)
}
