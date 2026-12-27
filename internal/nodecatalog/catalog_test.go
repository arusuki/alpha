package nodecatalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func testCatalog(t *testing.T) Catalog {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	c := Catalog{DB: db, Directory: t.TempDir(), InstanceID: "control-A"}
	transact(t, c, Initialize)
	return c
}

func transact(t *testing.T, c Catalog, run func(*sql.Tx) error) {
	t.Helper()
	tx, err := c.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func worker(id string) Node {
	return Node{ID: id, Name: "worker-" + id, Kind: "worker", InternalIP: "10.0.0.1", URL: "http://" + id, Token: strings.Repeat("token-"+id, 8)}
}

func storedToken(t *testing.T, c Catalog, id string) string {
	t.Helper()
	var token string
	if err := c.DB.QueryRow("SELECT token FROM cluster_nodes WHERE id=?", id).Scan(&token); err != nil {
		t.Fatal(err)
	}
	return token
}

func TestCatalogCredentials(t *testing.T) {
	c := testCatalog(t)
	a, b := worker("a"), worker("b")
	b.Kind, b.InternalIP = "registry", ""
	transact(t, c, func(tx *sql.Tx) error {
		if err := c.Insert(tx, b); err != nil {
			return err
		}
		if err := c.Insert(tx, a); err != nil {
			return err
		}
		nodes, err := c.ListTx(tx)
		if err != nil || !slices.Equal(nodes, []Node{a}) {
			t.Fatal("worker snapshot", err)
		}
		return nil
	})
	if info, err := os.Stat(filepath.Join(c.Directory, keyFile)); err != nil || info.Mode().Perm() != 0o600 || info.Size() != 32 {
		t.Fatal("key file", info, err)
	}
	if nodes, err := c.List(""); err != nil || !slices.Equal(nodes, []Node{a, b}) {
		t.Fatal("directory order or credentials", err)
	}
	before := storedToken(t, c, a.ID)
	if !strings.HasPrefix(before, "v1:") || strings.Contains(before, a.Token) {
		t.Fatal("unencrypted token")
	}
	a.Name, a.Token = "renamed", strings.Repeat("new-token", 6)
	transact(t, c, func(tx *sql.Tx) error { return c.Update(tx, a) })
	after := storedToken(t, c, a.ID)
	if !strings.HasPrefix(after, "v1:") || after == before || strings.Contains(after, a.Token) {
		t.Fatal("token not rotated")
	}
	got, err := c.Get(a.ID)
	if err != nil || got != a {
		t.Fatal("updated worker", err)
	}
	if body, err := json.Marshal(got); err != nil || bytes.Contains(body, []byte(a.Token)) || bytes.Contains(body, []byte("token")) {
		t.Fatal("credential in JSON", err)
	}
	transact(t, c, func(tx *sql.Tx) error { return c.Delete(tx, b.ID) })
	if _, err := c.Get(b.ID); err == nil {
		t.Fatal("deleted registry found")
	}
}

func TestCredentialBoundToControlAndNode(t *testing.T) {
	c := testCatalog(t)
	a, b := worker("a"), worker("b")
	transact(t, c, func(tx *sql.Tx) error {
		if err := c.Insert(tx, a); err != nil {
			return err
		}
		return c.Insert(tx, b)
	})
	other := c
	other.InstanceID = "control-B"
	if _, err := other.Get(a.ID); err == nil {
		t.Fatal("accepted different control")
	}
	for _, bad := range []string{storedToken(t, c, a.ID), b.Token, "v1:invalid"} {
		if _, err := c.DB.Exec("UPDATE cluster_nodes SET token=? WHERE id=?", bad, b.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Get(b.ID); err == nil {
			t.Fatal("accepted wrong node or format")
		}
		if nodes, err := c.List(""); err == nil || nodes != nil {
			t.Fatal("returned partial list")
		}
		transact(t, c, func(tx *sql.Tx) error {
			if err := c.Update(tx, b); err == nil {
				t.Fatal("overwrote unauthenticated token")
			}
			return nil
		})
	}
}

func TestUnavailableKeyFailsClosed(t *testing.T) {
	for _, fault := range []string{"missing", "short", "wrong", "permissions"} {
		t.Run(fault, func(t *testing.T) {
			c := testCatalog(t)
			a := worker("a")
			transact(t, c, func(tx *sql.Tx) error { return c.Insert(tx, a) })
			before := storedToken(t, c, a.ID)
			path := filepath.Join(c.Directory, keyFile)
			var err error
			switch fault {
			case "missing":
				err = os.Remove(path)
			case "short":
				err = os.WriteFile(path, []byte("short"), 0o600)
			case "wrong":
				err = os.WriteFile(path, make([]byte, 32), 0o600)
			case "permissions":
				err = os.Chmod(path, 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			original, readErr := os.ReadFile(path)
			if _, err := c.Get(a.ID); err == nil {
				t.Fatal("failed to reject key")
			}
			if _, err := c.List(""); err == nil {
				t.Fatal("read credentials")
			}
			a.Token = ""
			if got, err := c.GetMeta(a.ID); err != nil || got != a {
				t.Fatal("get metadata", err)
			}
			if got, err := c.ListMeta(""); err != nil || !slices.Equal(got, []Node{a}) {
				t.Fatal("list metadata", err)
			}
			transact(t, c, func(tx *sql.Tx) error {
				if ids, err := WorkerIDs(tx); err != nil || !slices.Equal(ids, []string{a.ID}) {
					t.Fatal("worker IDs", err)
				}
				if _, err := c.ListTx(tx); err == nil {
					t.Fatal("worker credentials")
				}
				if c.Insert(tx, worker("b")) == nil || c.Update(tx, worker("a")) == nil || c.Delete(tx, a.ID) == nil {
					t.Fatal("allowed a write")
				}
				return nil
			})
			if storedToken(t, c, a.ID) != before {
				t.Fatal("ciphertext changed")
			}
			now, err := os.ReadFile(path)
			if !bytes.Equal(original, now) || errors.Is(readErr, os.ErrNotExist) != errors.Is(err, os.ErrNotExist) {
				t.Fatal("key changed or recreated")
			}
			if fault == "permissions" {
				if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
					t.Fatal("changed key permissions", err)
				}
			}
		})
	}
}
