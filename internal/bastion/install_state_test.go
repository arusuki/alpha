package bastion

import (
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

func TestShareOperationParsingHasNoSideEffects(t *testing.T) {
	for _, tc := range []struct {
		args                  []string
		serve, uninstall, add bool
	}{
		{args: []string{"--listen-host", "100.64.0.2", "--control-url", "http://10.0.0.2"}},
		{args: []string{"--serve"}, serve: true},
		{args: []string{"--uninstall", "--no-reload", "--no-service"}, uninstall: true},
		{args: []string{"--add-control-key", testKey, "--add-control-key", testKey}, add: true},
	} {
		o, err := parseShareOptions(tc.args, io.Discard)
		if err != nil || o.serve != tc.serve || o.uninstall != tc.uninstall || o.addOnly != tc.add {
			t.Fatal(tc.args, o, err)
		}
		if tc.add && !slices.Equal(o.ControlKeys, []string{testKey}) {
			t.Fatal("duplicate management entry")
		}
		if tc.uninstall && (!o.noReload || !o.noService) {
			t.Fatal("lost uninstall flags")
		}
	}
	for _, args := range [][]string{
		{"--listen-host", "100.64.0.2", "--control-url", "http://100.64.0.2:8765"},
		{"--uninstall", "--serve"},
		{"--serve", "--no-service"},
		{"--add-control-key", testKey, "--status-port", "8765"},
	} {
		if _, err := parseShareOptions(args, io.Discard); err == nil {
			t.Fatal("accepted mixed operation", args)
		}
	}
}

func TestKeyLockLifetimeAndRollbackIdentity(t *testing.T) {
	store, c := testKeyStore(t)
	r, err := os.OpenRoot(filepath.Join(store.path, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	lock, err := lockKeyFiles(r, c)
	if err != nil {
		t.Fatal(err)
	}
	if added, err := lockKeyFiles(r, c); err == nil {
		added.Close()
		t.Fatal("conflicting key update admitted")
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err = lockKeyFiles(r, c)
	if err != nil {
		t.Fatal("closing file did not release lock", err)
	}
	defer lock.Close()
	if err = r.Rename(".lock", "previous"); err != nil {
		t.Fatal(err)
	}
	if err = r.WriteFile(".lock", []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = removeCreatedLock(r.Name(), lock); err == nil {
		t.Fatal("deleted a replacement lock")
	}
	if data, err := r.ReadFile(".lock"); err != nil || string(data) != "unrelated" {
		t.Fatal("replacement file changed", err)
	}
	if err = r.Rename("previous", ".lock"); err != nil {
		t.Fatal(err)
	}
	if err = removeCreatedLock(r.Name(), lock); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Lstat(".lock"); !os.IsNotExist(err) {
		t.Fatal("left lock in fresh directory", err)
	}
}

func TestShareAccountIdentityRecheckedBeforeRemoval(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	actual, err := lookupShareAccount(u.Username)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := actual.userExists(); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, changed := range []shareAccount{
		{actual.name, actual.home, actual.uid + 1, actual.gid},
		{actual.name, actual.home, actual.uid, actual.gid + 1},
		{actual.name, actual.home + "/different", actual.uid, actual.gid},
	} {
		if ok, err := changed.userExists(); err == nil || ok {
			t.Fatal("accepted changed account")
		}
	}
	g, err := user.LookupGroupId(strconv.Itoa(actual.gid))
	if err != nil {
		t.Skip("primary group name unavailable")
	}
	wrong := shareAccount{name: g.Name, gid: actual.gid + 1}
	if ok, err := wrong.groupExists(); err == nil || ok {
		t.Fatal("accepted replacement group")
	}
}
