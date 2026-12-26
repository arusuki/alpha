package process

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
	"google.golang.org/protobuf/encoding/protojson"
)

func writeEvents(t *testing.T, path string, events []*tetragon.GetEventsResponse, asArray bool) {
	t.Helper()
	records := make([][]byte, 0, len(events))
	for _, event := range events {
		raw, err := protojson.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, raw)
	}
	body := []byte{}
	if asArray {
		body = append(body, '[')
	}
	for i, record := range records {
		if i > 0 {
			if asArray {
				body = append(body, ',')
			} else {
				body = append(body, '\n')
			}
		}
		body = append(body, record...)
	}
	if asArray {
		body = append(body, ']')
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A dump captured with `tetra getevents -o json` must rebuild the same forest
// the live agent would have produced.
func TestReplayRebuildsForestFromJSONDump(t *testing.T) {
	parent := proc("parent", "", "/bin/bash", "-l", "abc123", 100, 0)
	child := proc("child", "parent", "/usr/bin/python", "train.py", "abc123", 200, time.Second)
	shortLived := proc("gone", "parent", "/usr/bin/curl", "http://example", "abc123", 300, 2*time.Second)
	host := proc("sshd", "", "/usr/sbin/sshd", "-D", "", 900, 0)
	path := filepath.Join(t.TempDir(), "events.jsonl")
	writeEvents(t, path, []*tetragon.GetEventsResponse{
		execEvent(shortLived),
		exitEvent(shortLived),
		execEvent(parent),
		execEvent(child),
		execEvent(host),
	}, false)

	builder := NewBuilder()
	stats, err := Replay(context.Background(), path, builder)
	if err != nil {
		t.Fatal(err)
	}
	if stats.BootstrapOK || stats.Bootstrapped != 0 {
		t.Fatalf("replay reported a bootstrap: %+v", stats)
	}
	if stats.Exec != 4 || stats.Exit != 1 {
		t.Fatalf("exec = %d, exit = %d; want 4 and 1", stats.Exec, stats.Exit)
	}
	forest := builder.Snapshot(Options{})
	container := onlyContainer(t, forest, "abc123")
	if container.ProcessCount != 2 {
		t.Fatalf("process count = %d, want 2", container.ProcessCount)
	}
	if len(container.Roots) != 1 || container.Roots[0].ExecID != "parent" {
		t.Fatalf("roots = %+v, want a single parent root", container.Roots)
	}
	if len(container.Roots[0].Children) != 1 || container.Roots[0].Children[0].ExecID != "child" {
		t.Fatalf("children = %+v, want only the surviving child", container.Roots[0].Children)
	}
}

// The array form must parse as well, since a dump can be assembled by tools
// that wrap the stream in a JSON array.
func TestReplayAcceptsJSONArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	writeEvents(t, path, []*tetragon.GetEventsResponse{
		execEvent(proc("parent", "", "/bin/bash", "", "abc123", 100, 0)),
		execEvent(proc("child", "parent", "/bin/sh", "-c sleep", "abc123", 200, time.Second)),
	}, true)

	builder := NewBuilder()
	if _, err := Replay(context.Background(), path, builder); err != nil {
		t.Fatal(err)
	}
	if len(builder.Snapshot(Options{}).Containers) != 1 {
		t.Fatal("array-form dump did not rebuild the forest")
	}
}

// The committed fixture is what the README tells users to replay, so keep it
// wired to the builder rather than letting it drift.
func TestReplayCommittedFixture(t *testing.T) {
	builder := NewBuilder()
	stats, err := Replay(context.Background(), "../../tests/fixtures/tetragon-events.jsonl", builder)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Exec != 8 || stats.Exit != 1 {
		t.Fatalf("exec = %d, exit = %d; want 8 and 1", stats.Exec, stats.Exit)
	}
	forest := builder.Snapshot(Options{IncludeHost: true})
	totals := map[string]int{}
	for _, container := range forest.Containers {
		totals[container.ID] = container.ProcessCount
	}
	if len(forest.Containers) != 2 || totals["3f2a9c8b1d4e"] != 3 || totals["b7c1e0f2a9d3"] != 2 {
		t.Fatalf("containers = %d, counts = %v; want 2 containers with 3 and 2 processes", len(forest.Containers), totals)
	}
	if forest.Host == nil || forest.Host.ProcessCount != 2 {
		t.Fatalf("host = %+v, want 2 host processes", forest.Host)
	}
}

func TestReplayRejectsMalformedInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Replay(context.Background(), path, NewBuilder()); err == nil {
		t.Fatal("expected a malformed event line to fail collection")
	}
	if _, err := splitEvents([]byte("[1,")); err == nil {
		t.Fatal("expected a malformed array to fail parsing")
	}
	if records, err := splitEvents([]byte("  \n \n")); err != nil || len(records) != 0 {
		t.Fatalf("blank input = %v, %v; want no records and no error", records, err)
	}
}

func TestReplayCLIWritesPrivateSnapshotOnlyOnSuccess(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "forest.json")
	if err := RunCLI(t.Context(), []string{"--events-file", "../../tests/fixtures/tetragon-events.jsonl", "--host", "--duration", "1ns", "-o", out}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(out)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	raw, err := os.ReadFile(out)
	var forest Forest
	if err != nil || !bytes.HasSuffix(raw, []byte("\n")) || json.Unmarshal(raw, &forest) != nil || forest.Bootstrapped || len(forest.Containers) != 2 || forest.Host == nil || forest.Host.ProcessCount != 2 {
		t.Fatal("invalid replay output", forest, err)
	}
	broken := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(broken, []byte("{}\n\ninvalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunCLI(t.Context(), []string{"--events-file", broken, "--output", out}); err == nil || !strings.Contains(err.Error(), "event 2:") {
		t.Fatal("expected indexed event error", err)
	}
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, raw) {
		t.Fatal("corrupt input replaced the last snapshot", err)
	}
}
