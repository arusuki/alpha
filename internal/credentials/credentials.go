// Package credentials encrypts service credentials using a private key in the data directory.
package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"project-alpha/internal/fsutil"
)

const Prefix = "v1:"

func readKey(directory, filename string) ([]byte, error) {
	path := filepath.Join(directory, filename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("credential encryption key is missing (%s); restore it or use a new data directory: %w", filename, os.ErrNotExist)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("credential encryption key must be a regular file with permissions 0600: %s", path)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		clear(key)
		return nil, fmt.Errorf("invalid credential encryption key in %s; restore it or use a new data directory", path)
	}
	return key, nil
}

func createKey(directory, filename string) ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	err := fsutil.CreatePrivateExclusive(filepath.Join(directory, filename), key)
	if err != nil {
		clear(key)
		if errors.Is(err, os.ErrExist) {
			return readKey(directory, filename)
		}
		return nil, err
	}
	return key, nil
}

func credentialCipher(key []byte) (cipher.AEAD, error) {
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Encrypt can create a missing key only before the first ciphertext is stored.
func Encrypt(directory, filename, purpose, plaintext string, hasCiphertext bool) (string, error) {
	key, err := readKey(directory, filename)
	if !hasCiphertext && errors.Is(err, os.ErrNotExist) {
		key, err = createKey(directory, filename)
	}
	if err != nil {
		return "", err
	}
	gcm, err := credentialCipher(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), []byte(purpose))
	return Prefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Decrypt never recreates a missing key or accepts an unknown ciphertext format.
func Decrypt(directory, filename, purpose, encoded string) (string, error) {
	if !strings.HasPrefix(encoded, Prefix) {
		return "", fmt.Errorf("invalid encrypted credential format; use a new data directory")
	}
	data, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encoded, Prefix))
	if err != nil {
		return "", fmt.Errorf("invalid encrypted credential format; use a new data directory")
	}
	key, err := readKey(directory, filename)
	if err != nil {
		return "", err
	}
	gcm, err := credentialCipher(key)
	if err != nil {
		return "", err
	}
	if len(data) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("invalid encrypted credential format; use a new data directory")
	}
	plaintext, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], []byte(purpose))
	if err != nil {
		return "", fmt.Errorf("cannot decrypt credential; restore %s or use a new data directory", filename)
	}
	defer clear(plaintext)
	return string(plaintext), nil
}
