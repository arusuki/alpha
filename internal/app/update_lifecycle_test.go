package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"project-alpha/internal/cluster"
	"project-alpha/internal/platform"
	"project-alpha/internal/updater"
	"project-alpha/internal/updates"
)

func TestStartupReevaluatesSavedRelease(t *testing.T) {
	for _, role := range []string{"control", "registry", "worker"} {
		t.Run(role, func(t *testing.T) {
			tag := "v0.3.3"
			if role == "worker" {
				tag = "v0.3.2"
			}
			root := t.TempDir()
			directory := filepath.Join(root, "data")
			if err := os.Mkdir(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(root, "project-alpha")
			build := exec.Command("go", "build", "-ldflags=-X project-alpha/internal/buildinfo.Version=v0.3.2", "-o", binary, "./cmd/project-alpha")
			build.Dir = "../.."
			if output, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build: %v: %s", err, output)
			}
			helper := filepath.Join(root, "alpha-updater")
			if err := os.WriteFile(helper, []byte("#!/bin/sh\nif [ \"$1\" = --service-protocol ]; then echo 4; fi\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			m, err := updates.New(directory, role, strings.Repeat("a", 32))
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Save(1, updates.Config{Command: helper, Repo: "arusuki/alpha", Automatic: true}); err != nil {
				t.Fatal(err)
			}
			if err := m.Receive(updates.Release{Delivery: "installed", Repo: "arusuki/alpha", Tag: tag, Published: time.Now()}); err != nil {
				t.Fatal(err)
			}
			m.Close()
			logfile, err := os.Create(filepath.Join(root, "service.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer logfile.Close()
			cmd := exec.Command(binary, "serve", "--"+role, "--data-dir", directory, "--port", "0", "--tetragon-socket", filepath.Join(root, "absent.sock"))
			cmd.Env = append(os.Environ(), "PROJECT_ALPHA_WORKER_TOKEN="+strings.Repeat("u", 32), "REG_PASS=Abcd1234")
			cmd.Stdout = logfile
			cmd.Stderr = logfile
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			defer cmd.Process.Kill()
			completed := false
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
				raw, _ := os.ReadFile(filepath.Join(directory, "update-result.json"))
				var result updater.ServiceResult
				if json.Unmarshal(raw, &result) == nil && result.State == "completed" {
					completed = true
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if !completed {
				t.Fatal("service did not reevaluate saved release on startup")
			}
			p, err := updater.ReadServicePlan(filepath.Join(directory, "update-service.json"))
			if err != nil || p.ServicesOnly != (role == "worker") || p.Tag != tag || p.Role != role {
				t.Fatal("wrong startup update plan", p, err)
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("service did not stop")
			}
		})
	}
}

func TestUpdaterHandoffReleasedLock(t *testing.T) {
	directory := os.Getenv("ALPHA_TEST_HANDOFF_DIRECTORY")
	if directory == "" {
		return
	}
	db, err := platform.OpenExistingDatabase(directory, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if os.Getenv("ALPHA_TEST_PREPARING") == "1" {
		if os.Getenv(updater.PrepareProxyEnv) != "http://127.0.0.1:7890" {
			t.Fatal("missing preparation proxy")
		}
		if lock, err := db.LockService(); err == nil {
			lock.Close()
			t.Fatal("service released its lock before download")
		}
		if err := os.WriteFile(filepath.Join(directory, "prepare-started"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ready := false
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat(filepath.Join(directory, "prepare-release")); err == nil {
				ready = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !ready {
			t.Fatal("preparation was never released")
		}
		path := filepath.Join(directory, "update-service.json")
		p, err := updater.ReadServicePlan(path)
		if err != nil {
			t.Fatal(err)
		}
		stage, err := os.MkdirTemp(filepath.Dir(p.Executable), ".alpha-stage-")
		if err != nil {
			t.Fatal(err)
		}
		p.Prepared = &updater.PreparedUpdate{Stage: stage, Tag: "v0.3.3", Installed: "v0.3.2"}
		if err := updater.WriteJSON(path, p); err != nil {
			t.Fatal(err)
		}
		return
	}
	lock, err := db.LockService()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	raw, err := os.ReadFile(filepath.Join(directory, "update-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan updater.ServicePlan
	if err = json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Role != "worker" || plan.Format != updater.ServiceProtocol || os.Getenv(updater.PrepareProxyEnv) != "" || strings.Contains(string(raw), "127.0.0.1:7890") || plan.Repo != "arusuki/alpha" || len(plan.Arguments) == 0 || plan.Arguments[0] != "serve" {
		t.Fatalf("invalid handoff: %+v", plan)
	}
	if err = os.WriteFile(filepath.Join(directory, "handoff-checked"), []byte(fmt.Sprint(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWebUpdateClosesServiceBeforeExec(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "data")
	binary := filepath.Join(root, "project-alpha")
	build := exec.Command("go", "build", "-ldflags=-X project-alpha/internal/buildinfo.Version=v0.3.2", "-o", binary, "./cmd/project-alpha")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, output)
	}
	helper := filepath.Join(root, "alpha-updater")
	// Test executable checks the real process's released lock after exec.
	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'" }
	script := "#!/bin/sh\nif [ \"$1\" = --service-protocol ]; then echo 4; exit 0; fi\nif [ \"$1\" = _prepare ]; then export ALPHA_TEST_PREPARING=1; fi\nexec " + quote(os.Args[0]) + " -test.run=^TestUpdaterHandoffReleasedLock$ >&2\n"
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	logfile, err := os.Create(filepath.Join(root, "service.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logfile.Close()
	token := strings.Repeat("u", 32)
	cmd := exec.Command(binary, "serve", "--worker", "--data-dir", directory, "--port", "0", "--tetragon-socket", filepath.Join(root, "absent.sock"))
	cmd.Stdout = logfile
	cmd.Stderr = logfile
	cmd.Env = append(os.Environ(), "PROJECT_ALPHA_WORKER_TOKEN="+token, "ALPHA_TEST_HANDOFF_DIRECTORY="+directory)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var address string
	pattern := regexp.MustCompile(`project alpha: (http://127\.0\.0\.1:\d+)`)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		raw, _ := os.ReadFile(logfile.Name())
		if match := pattern.FindStringSubmatch(string(raw)); match != nil {
			address = match[1]
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if address == "" {
		raw, _ := os.ReadFile(logfile.Name())
		t.Fatalf("service not started: %s", raw)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	request := func(method, path, body, id string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(method, address+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Alpha-Node", id)
		r.Header.Set("X-Alpha-User", `{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","username":"admin","role":"admin"}`)
		r.Header.Set("Content-Type", "application/json")
		res, e := client.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		return res
	}
	response := request("GET", "/api/worker/info", "", "")
	var info cluster.Info
	json.NewDecoder(response.Body).Decode(&info)
	response.Body.Close()
	raw, _ := json.Marshal(map[string]any{"revision": 1, "config": updates.Config{Command: helper, Repo: "arusuki/alpha", Proxy: "http://127.0.0.1:7890"}})
	response = request("PUT", updates.Path+"/settings", string(raw), info.ID)
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("settings: %s", body)
	}
	response = request("POST", updates.Path+"/update", "{}", info.ID)
	body, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 202 {
		t.Fatalf("update: %s", body)
	}
	ready := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(filepath.Join(directory, "prepare-started")); err == nil {
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("background preparation did not start")
	}
	response = request("GET", updates.Path+"/health", "", info.ID)
	body, _ = io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(string(body), `"update_state":"downloading"`) {
		t.Fatalf("service unavailable during download: %s", body)
	}
	if err := os.WriteFile(filepath.Join(directory, "prepare-release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			raw, _ := os.ReadFile(logfile.Name())
			t.Fatalf("handoff: %v %s", err, raw)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("service did not hand off")
	}
	checked, err := os.ReadFile(filepath.Join(directory, "handoff-checked"))
	if err != nil || string(checked) != fmt.Sprint(cmd.Process.Pid) {
		t.Fatalf("handoff did not retain process or release lock: %s %v", checked, err)
	}
}
