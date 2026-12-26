package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEncryptPreservesUnavailableKey(t *testing.T) {
	dir := t.TempDir()
	name := "existing.key"
	path := filepath.Join(dir, name)
	if _, err := Encrypt(dir, name, "config", "value", true); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected missing key error", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing key replaced", err)
	}
	if err := os.WriteFile(path, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, existing := range []bool{true, false} {
		if _, err := Encrypt(dir, name, "config", "value", existing); err == nil {
			t.Fatal("invalid key accepted")
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "invalid" {
			t.Fatal("invalid key replaced", err)
		}
	}
}
