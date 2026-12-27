package storage

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"project-alpha/internal/platform"

	"golang.org/x/sys/unix"
)

func TestListWorkspaceEntryKinds(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	var out bytes.Buffer
	if err := listWorkspace(dir, "", 0, &out); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Entries []struct {
			Name, Kind string
			Allocated  *int64
		}
	}
	if err := json.Unmarshal(out.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"dir": "directory", "file": "file", "link": "symlink"}
	for _, row := range page.Entries {
		if row.Kind != want[row.Name] || (row.Allocated != nil) != (row.Kind == "file") {
			t.Fatal(row)
		}
		delete(want, row.Name)
	}
	if len(want) != 0 {
		t.Fatal("missing entries", want)
	}
}

// Drive the real helper one fragment at a time. All mounts, the helper name
// and its control socket belong exclusively to this fixture.
func isolatedProbe(t *testing.T, plan workspacePlan) func(tallyPath) tallySample {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "alpha-probe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(dir) })
	socket := filepath.Join(dir, "worker.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0o666); err != nil {
		t.Fatal(err)
	}
	args, err := plan.runArgs(platform.RandomHex(16), socket)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--name")
	if i < 0 || args[i+1] != platform.WorkspaceName {
		t.Fatal("missing helper name")
	}
	args[i+1] = "alpha-probe-" + platform.RandomHex(10)
	node := workspaceEngine{node: &nodeWorkspace{run: runDocker}, endpoint: "unix:///var/run/docker.sock"}
	raw, err := node.docker(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(raw)
	if !containerPattern.MatchString(id) {
		t.Fatal("missing test helper ID")
	}
	t.Cleanup(func() { _, _ = node.docker(context.Background(), "rm", "-f", id) })
	listener.SetDeadline(time.Now().Add(8 * time.Second))
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
	return func(p tallyPath) tallySample {
		t.Helper()
		if err := enc.Encode([]tallyPath{p}); err != nil {
			t.Fatal(err)
		}
		var samples []tallySample
		if err := dec.Decode(&samples); err != nil || len(samples) != 1 {
			t.Fatal("invalid probe response", err)
		}
		return samples[0]
	}
}

func deepProbeDirectory(t *testing.T, root string) string {
	t.Helper()
	fd, err := unix.Open(root, directoryFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unix.Close(fd) }()
	part := strings.Repeat("p", 240)
	path := ""
	for len(path) <= 4096 {
		if err := unix.Mkdirat(fd, part, 0o700); err != nil {
			t.Fatal(err)
		}
		next, err := unix.Openat(fd, part, directoryFlags, 0)
		if err != nil {
			t.Fatal(err)
		}
		unix.Close(fd)
		fd = next
		path = filepath.Join(path, part)
	}
	return path
}

func TestDockerWorkspaceVanishedAndUnusualNames(t *testing.T) {
	if os.Getenv("PROJECT_ALPHA_TEST_WORKSPACE") != "1" {
		t.Skip("opt in to local Docker workspace integration")
	}
	root, detached := t.TempDir(), t.TempDir()
	const alias, detachedAlias = "/opt/alpha-usage/0", "/opt/alpha-usage/1"
	plan := workspacePlan{image: platform.WorkspaceImage(), digest: platform.RandomHex(32), memoryMiB: 128}
	plan.bind(root, alias)
	plan.bind(detached, detachedAlias)
	rawName := "raw-\xff"
	for _, name := range []string{"wide", "gone", rawName} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc", filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for i := range scanNames + 1 {
		if err := os.WriteFile(filepath.Join(root, "wide", strconv.Itoa(i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	longName := deepProbeDirectory(t, root)
	read := isolatedProbe(t, plan)
	top := read(tallyPath{Alias: alias})
	if top.Issue != scanOK || top.Dirs["gone"] == 0 || top.Dirs[rawName] == 0 {
		t.Fatal("fixture names did not survive helper transport")
	}
	for _, name := range []string{rawName, longName} {
		if sample := read(tallyPath{Alias: alias, Path: name}); sample.Issue != scanOK || sample.Inode == 0 {
			t.Fatal("physical path rejected", len(name), sample)
		}
	}
	for _, req := range []tallyPath{{Alias: alias, Path: "escape"}, {Alias: alias, Path: "../etc"}, {Alias: alias, Details: true}} {
		if sample := read(req); sample.Issue != scanPath || len(sample.Entries) != 0 {
			t.Fatal("unsafe read accepted", sample.Issue)
		}
	}
	if err := os.Remove(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	if sample := read(tallyPath{Alias: alias, Path: "gone"}); sample.Issue != scanGone {
		t.Fatal("child disappearance", sample)
	}
	wide := tallyPath{Alias: alias, Path: "wide"}
	if sample := read(wide); !sample.More || sample.Issue != scanOK {
		t.Fatal("wide directory never opened", sample)
	}
	if err := os.RemoveAll(filepath.Join(root, "wide")); err != nil {
		t.Fatal(err)
	}
	wide.Resume = true
	if sample := read(wide); sample.Issue != scanGone || sample.More {
		t.Fatal("parked descriptor retained unlinked data", sample)
	}
	if err := os.Remove(detached); err != nil {
		t.Fatal(err)
	}
	for _, req := range []tallyPath{{Alias: detachedAlias}, {Alias: detachedAlias, Path: "missing"}, {Alias: alias, Expected: &fileKey{Inode: 1}}, {Alias: "/opt/alpha-usage/2", Path: "missing"}} {
		if sample := read(req); sample.Issue != scanMount {
			t.Fatal("lost mount treated as a normal deletion", sample)
		}
	}
}
