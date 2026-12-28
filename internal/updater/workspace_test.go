package updater

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWorkspaceImagePreparation(t *testing.T) {
	const custom = "registry.example/alpha/ops:local"
	for _, tc := range []struct {
		name                             string
		local, offline, failPull, denied bool
		wantPull, wantError              bool
	}{
		{name: "cached", local: true},
		{name: "absent", wantPull: true},
		{name: "offline", offline: true, wantError: true},
		{name: "denied", denied: true, wantError: true},
		{name: "pull failure", failPull: true, wantPull: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PROJECT_ALPHA_WORKSPACE_IMAGE", custom)
			id := "sha256:" + strings.Repeat("a", 64)
			pulled := false
			docker := func(_ context.Context, endpoint string, args []string, _ []byte) ([]byte, error) {
				if endpoint != "unix:///test/docker.sock" {
					t.Fatal("wrong Docker daemon", endpoint)
				}
				switch {
				case slices.Equal(args, []string{"image", "inspect", "--format", "{{.Id}}", custom}):
					if tc.denied {
						return nil, errors.New("permission denied")
					}
					if !tc.local && !pulled {
						return nil, errImageMissing
					}
					return []byte(id), nil
				case slices.Equal(args, []string{"pull", custom}) && !pulled:
					pulled = true
					if tc.failPull {
						return nil, errors.New("registry unavailable")
					}
					return nil, nil
				default:
					t.Fatal(args)
					return nil, nil
				}
			}
			image, err := prepareWorkspaceImage(t.Context(), docker, "unix:///test/docker.sock", tc.offline, io.Discard)
			if (err != nil) != tc.wantError || pulled != tc.wantPull || err == nil && image != (workspaceImage{Ref: custom, ID: id}) {
				t.Fatal(image, err, pulled)
			}
		})
	}
}

func TestWorkspaceImageCheckedWithoutComposeServices(t *testing.T) {
	t.Setenv("PROJECT_ALPHA_WORKSPACE_IMAGE", "")
	_, db, stage := newDockerFixture(t)
	p, err := prepareContainers(t.Context(), db, stage, noDeployedServices, io.Discard)
	if err != nil || p.Workspace.Ref != "python:3.12-slim-bookworm" || len(p.Updates) != 0 {
		t.Fatal(p, err)
	}
	for _, image := range []string{"", "sha256:" + strings.Repeat("b", 64)} {
		inspect := func(_ context.Context, endpoint string, args []string, _ []byte) ([]byte, error) {
			if endpoint != "unix:///test/docker.sock" || args[0] != "image" || args[1] != "inspect" {
				t.Fatal(endpoint, args)
			}
			if image == "" {
				return nil, errImageMissing
			}
			return []byte(image), nil
		}
		if err := p.verify(t.Context(), db, inspect); err == nil {
			t.Fatal("prepared workspace image changed", image)
		}
	}
	t.Setenv("PROJECT_ALPHA_WORKSPACE_IMAGE", "example:changed")
	if err := p.verify(t.Context(), db, noDeployedServices); err == nil {
		t.Fatal("changed image reference accepted")
	}
}

func TestDockerMissingWorkspaceImage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("PROJECT_ALPHA_WORKSPACE_IMAGE", "")
	log := filepath.Join(dir, "calls")
	t.Setenv("ALPHA_DOCKER_CALLS", log)
	t.Setenv("DOCKER_HOST", "tcp://unwanted:2375")
	t.Setenv("DOCKER_CONTEXT", "unwanted")
	writeFile(t, filepath.Join(dir, "docker"), []byte(`#!/bin/sh
[ -z "$DOCKER_HOST$DOCKER_CONTEXT" ] && [ "$1 $2" = "--host unix:///test/docker.sock" ] || exit 5
echo "$@" >> "$ALPHA_DOCKER_CALLS"
case "$3" in
image)
 if [ ! -e "$ALPHA_DOCKER_CALLS.ready" ]; then
  echo "Error response from daemon: No such image: $7" >&2
  exit 1
 fi
 printf 'sha256:%064d\n' 1;;
pull) : > "$ALPHA_DOCKER_CALLS.ready";;
*) exit 2;;
esac
`))
	if _, err := prepareWorkspaceImage(t.Context(), runDocker, "unix:///test/docker.sock", false, io.Discard); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(log)
	if err != nil || strings.Count(string(raw), "image inspect") != 2 || strings.Count(string(raw), "pull python:3.12-slim-bookworm") != 1 {
		t.Fatal(string(raw), err)
	}
}

func TestWorkerCLIWaitsForWorkspace(t *testing.T) {
	for _, role := range []string{"auto", "worker"} {
		dir := t.TempDir()
		o := options{role: role, directory: dir, binDir: t.TempDir()}
		if err := reportCLI(o, io.Discard, func(io.Writer) error {
			return writeServiceSync(dir, "v0.9.0-rc4", "completed")
		}); err != nil {
			t.Fatal(err)
		}
		if r := readResult(t, dir); r.Tag != "v0.9.0-rc4" || r.State != "verifying" || !r.Finished.IsZero() {
			t.Fatal("reported success before worker start", r)
		}
	}
}

func TestWorkspaceSocketPinnedThroughMigration(t *testing.T) {
	fixture, db, stage := newDockerFixture(t)
	p, err := prepareContainers(t.Context(), db, stage, noDeployedServices, io.Discard)
	if err != nil || p.Endpoint != fixture.endpoint {
		t.Fatal(p, err)
	}
	t.Setenv(migrationEndpoint, p.Endpoint)
	if _, err = planContainers(t.Context(), db, stage, noDeployedServices, io.Discard, true); err != nil {
		t.Fatal(err)
	}
	// Simulate an external change to the historical database before migration.
	if _, err = db.SQL.Exec(`UPDATE container_settings SET value='{"endpoint":"unix:///changed.sock"}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	never := func(context.Context, string, []string, []byte) ([]byte, error) {
		t.Fatal("Docker command reached a different endpoint")
		return nil, nil
	}
	if err = p.verify(t.Context(), db, never); err == nil {
		t.Fatal("prepared endpoint drift accepted")
	}
	if _, err = planContainers(t.Context(), db, stage, never, io.Discard, true); err == nil {
		t.Fatal("migration used a different endpoint")
	}
}
