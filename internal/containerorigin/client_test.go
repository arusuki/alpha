package containerorigin

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResolveCurrentOwnership(t *testing.T) {
	parents := map[string]string{"child": "parent", "parent": "member", "cycle-a": "cycle-b", "cycle-b": "cycle-a"}
	for _, tc := range []struct {
		id     string
		owners map[string]string
		want   string
	}{
		{"child", map[string]string{"member": "alice"}, "alice"},
		{"child", map[string]string{"member": "alice", "child": "bob"}, "bob"},
		{"child", map[string]string{"member": "alice", "parent": ""}, ""},
		{"child", nil, ""},
		{"missing", nil, ""},
		{"cycle-a", nil, ""},
	} {
		if got := Resolve(tc.id, tc.owners, parents); got != tc.want {
			t.Fatalf("%s: got %q want %q", tc.id, got, tc.want)
		}
	}
}

func TestReadParentsBatchesAndRejectsUnrequestedRecords(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "origin-client-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	parent := strings.Repeat("f", 64)
	var calls atomic.Int32
	var bad atomic.Bool
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		ids := r.URL.Query()["container_id"]
		if len(ids) > 128 || len(ids) == 0 {
			t.Error("invalid batch", len(ids))
		}
		result := Response{Version: Version, Origins: []Record{}}
		for _, id := range ids {
			result.Origins = append(result.Origins, Record{Version: Version, ContainerID: id, Source: Source{PID: 123, StartTicks: 1, ContainerID: parent}})
		}
		if bad.Load() {
			result.Origins[0].ContainerID = parent
		}
		json.NewEncoder(w).Encode(result)
	})}
	go server.Serve(listener)
	defer server.Close()
	ids := []string{}
	for i := range 260 {
		ids = append(ids, fmt.Sprintf("%064x", i))
	}
	ids = append(ids, ids[0])
	parents, err := ReadParents(context.Background(), socket, ids)
	if err != nil || len(parents) != 260 || calls.Load() != 3 {
		t.Fatalf("batching: calls=%d parents=%d err=%v", calls.Load(), len(parents), err)
	}
	// Synchronization through HTTP completion ensures the handler has returned.
	bad.Store(true)
	if parents, err = ReadParents(context.Background(), socket, ids[:1]); err == nil || parents != nil {
		t.Fatal("accepted an unsolicited record")
	}
}

func TestControlMethodsAndVersionErrors(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "origin-control-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != ControlPath {
			t.Error(r.URL)
		}
		if r.Method == http.MethodPost {
			var request struct {
				Service string
				Args    []string
			}
			if r.URL.RawQuery != "" || json.NewDecoder(r.Body).Decode(&request) != nil || request.Service != "dram-bw" || strings.Join(request.Args, " ") != "add target" {
				t.Error("bad mutation", r.URL, request)
			}
			fmt.Fprint(w, `{"output":"attached"}`)
			return
		}
		if r.Method != http.MethodGet || r.ContentLength != 0 {
			t.Error(r.Method, r.ContentLength)
		}
		switch r.URL.RawQuery {
		case "command=list":
			fmt.Fprint(w, `{"output":"[]"}`)
		case "command=status&service=dram-bw":
			fmt.Fprint(w, `{"output":"diag","error":"not running"}`)
		case "command=bindings&service=rootless-docker":
			http.Error(w, "需要 POST", http.StatusMethodNotAllowed)
		default:
			t.Error("bad query", r.URL)
			w.WriteHeader(400)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	if out, err := ReadControl(t.Context(), socket, "", "list"); err != nil || out != "[]" {
		t.Fatal(out, err)
	}
	if out, err := ReadControl(t.Context(), socket, "dram-bw", "status"); err == nil || err.Error() != "not running" || out != "diag" {
		t.Fatal(out, err)
	}
	if _, err := ReadControl(t.Context(), socket, "rootless-docker", "bindings"); err == nil || !strings.Contains(err.Error(), "重新构建并部署 rootless-docker") || !strings.Contains(err.Error(), socket) {
		t.Fatal(err)
	}
	if out, err := RunControl(t.Context(), socket, "dram-bw", []string{"add", "target"}); err != nil || out != "attached" {
		t.Fatal(out, err)
	}
	if _, err := ReadControl(t.Context(), socket, "", "remove"); err == nil {
		t.Fatal("mutation accepted as read")
	}
	if _, err := RunControl(t.Context(), socket, "", []string{"status"}); err == nil {
		t.Fatal("read accepted as mutation")
	}
	if n := calls.Load(); n != 4 {
		t.Fatal("unexpected retry or invalid command sent", n)
	}
}
