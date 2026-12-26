package rootless

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDRAMControlCannotManageRootlessEngine(t *testing.T) {
	d := newDaemon(t.Context(), &mountJournal{manager: newServiceManager(t.Context(), serviceDRAM), sourceSocket: "/missing/dram.sock"})
	for _, args := range [][]string{{"restart"}, {"proxy"}, {"docker", "info"}, {"test", "up"}, {"daemon"}} {
		raw, _ := json.Marshal(controlRequest{Args: args})
		w := httptest.NewRecorder()
		d.control(w, httptest.NewRequest("POST", controlPath, strings.NewReader(string(raw))))
		if w.Code != 400 {
			t.Fatal(args, w.Code, w.Body.String())
		}
	}
	if d.journal.sourceSocket != "/missing/dram.sock" {
		t.Fatal(d.journal.sourceSocket)
	}
	if err := d.journal.verifySource(); err == nil {
		t.Fatal("missing sampling socket accepted")
	}
}

func TestDRAMDockerReadAPI(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dram-api-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected mutation", r.Method)
		}
		switch r.URL.Path {
		case "/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("must include stopped containers")
			}
			w.Write([]byte(`[{"Id":"abc"},{"Id":"def"}]`))
		case "/containers/abc/json":
			w.Write([]byte(`{"Id":"abc","State":{"Pid":55,"Running":true}}`))
		case "/info":
			w.Write([]byte(`{"SecurityOptions":[]}`))
		default:
			http.Error(w, "unavailable", 503)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	host := "unix://" + path
	m := newServiceManager(t.Context(), serviceDRAM)
	m.dramTransport = unixTransport
	ids, err := m.listContainerIDs(account{}, host)
	if err != nil || strings.Join(ids, ",") != "abc,def" {
		t.Fatal(ids, err)
	}
	info, err := m.dockerInfo(account{}, host)
	if err != nil || info.SecurityOptions == nil {
		t.Fatal(info, err)
	}
	c, err := m.inspectContainer(account{}, host, "abc")
	if err != nil || c.Id != "abc" || c.State.Pid != 55 {
		t.Fatal(c, err)
	}
	if _, err = m.inspectContainer(account{}, host, "missing"); err == nil {
		t.Fatal("Docker error ignored")
	}
	if _, err = m.inspectContainer(account{}, host, "../invalid"); err == nil {
		t.Fatal("invalid container accepted")
	}
}

func TestServiceControlRejectsWrongManager(t *testing.T) {
	for _, kind := range []serviceKind{serviceRootless, serviceDRAM} {
		d := newDaemon(t.Context(), &mountJournal{manager: newServiceManager(t.Context(), kind)})
		service := "dram-bw"
		if kind == serviceDRAM {
			service = "rootless-docker"
		}
		raw, _ := json.Marshal(controlRequest{Args: []string{"add", "container"}, Service: service})
		w := httptest.NewRecorder()
		d.control(w, httptest.NewRequest("POST", controlPath, strings.NewReader(string(raw))))
		if w.Code != 400 || !strings.Contains(w.Body.String(), "服务不匹配") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}
