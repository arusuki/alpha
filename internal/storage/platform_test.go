package storage

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"testing"

	web "project-alpha/dist"
	"project-alpha/internal/platform"
	"project-alpha/internal/testutil"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "workspace-helper" {
		if err := WorkspaceHelper(context.Background(), os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type testPlatform struct {
	*testutil.Client
	api *Handler
}

func newTestPlatform(t *testing.T) *testPlatform {
	db, err := platform.OpenDatabase(t.TempDir(), func(tx *sql.Tx) error {
		if err := platform.InstallOwners(tx); err != nil {
			return err
		}
		if err := platform.InstallContainers(tx); err != nil {
			return err
		}
		return platform.InitializeContainerSettings(tx, `{"endpoint":"unix:///var/run/docker.sock"}`)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	if _, err := db.SQL.Exec("INSERT INTO service_identity VALUES(1,'worker','node-1')"); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(db)
	t.Cleanup(handler.Close)
	var server http.Handler = platform.NewServer(db, handler, web.Assets, nil, false)
	return &testPlatform{&testutil.Client{T: t, Handler: server}, handler}
}
