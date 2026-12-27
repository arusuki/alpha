package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"project-alpha/internal/cluster"
	"project-alpha/internal/fsutil"
	"project-alpha/internal/platform"
)

func readServiceToken(directory, mode string) (string, error) {
	path := filepath.Join(directory, mode+"-token")
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return "", fmt.Errorf("%s token must be a regular file with permissions 0600: %s", mode, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	token := strings.TrimSpace(string(raw))
	if !cluster.ValidToken(token) {
		return "", fmt.Errorf("invalid saved %s token in %s; restore the token file", mode, path)
	}
	return token, nil
}

// Keep the generated credential with the node's persistent identity. Publish a
// complete file atomically, without overwriting an existing or concurrent token.
func ensureServiceToken(directory, mode string) (string, error) {
	token, err := readServiceToken(directory, mode)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return token, err
	}
	token = platform.RandomHex(32)
	data := []byte(token + "\n")
	defer clear(data)
	err = fsutil.CreatePrivateExclusive(filepath.Join(directory, mode+"-token"), data)
	if errors.Is(err, os.ErrExist) {
		return readServiceToken(directory, mode)
	}
	if err != nil {
		return "", err
	}
	return token, nil
}

func readSecret(path, environment string) (string, error) {
	if path == "" {
		return os.Getenv(environment), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s file: %w", environment, err)
	}
	return strings.TrimSpace(string(raw)), nil
}
