package containers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"project-alpha/internal/platform"
)

func TestRootlessContainers(t *testing.T) {
	db, err := platform.OpenDatabase(t.TempDir(), Initialize)
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, err := RootlessContainers(t.Context(), db); !errors.Is(err, exec.ErrNotFound) {
		t.Fatal(err)
	}
	socket, err := RootlessControlSocket(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOCKET", socket)
	script := "#!/bin/sh\n" + `[ "$1" = --host ] && [ "$2" = "unix://$SOCKET" ] || exit 1
case "$3" in
info) echo "$SECURITY";;
ps) echo "$IDS";;
*) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RootlessContainers(ctx, db); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	t.Setenv("SECURITY", `["name=seccomp"]`)
	if _, err := RootlessContainers(t.Context(), db); err == nil {
		t.Fatal("rootful engine accepted")
	}
	t.Setenv("SECURITY", `["name=rootless"]`)
	id := strings.Repeat("a", 64)
	t.Setenv("IDS", id+"\nshort")
	if _, err := RootlessContainers(t.Context(), db); err == nil {
		t.Fatal("short ID accepted")
	}
	t.Setenv("IDS", id)
	if ids, err := RootlessContainers(t.Context(), db); err != nil || !slices.Equal(ids, []string{id}) {
		t.Fatal(ids, err)
	}
}
