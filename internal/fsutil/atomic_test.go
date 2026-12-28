package fsutil

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWritePrivateReplacesFileAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err = WritePrivate(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
		t.Fatal(string(data), err)
	}
	var buf [3]byte
	if _, err := old.Read(buf[:]); err != nil || string(buf[:]) != "old" {
		t.Fatal(string(buf[:]), err)
	}
	subdir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(subdir, []byte("bad")); err == nil {
		t.Fatal("replaced a directory")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Fatal(files, err)
	}
}

func TestPrivatePublication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credential")
	const n = 12
	results := make(chan error, n)
	for i := range n {
		go func() {
			results <- CreatePrivateExclusive(path, bytes.Repeat([]byte{byte(i)}, 4096))
		}()
	}
	winners := 0
	for range n {
		err := <-results
		if err == nil {
			winners++
		} else if !errors.Is(err, os.ErrExist) {
			t.Error(err)
		}
	}
	if winners != 1 {
		t.Fatalf("got %d successful creates", winners)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) != 4096 || !bytes.Equal(data, bytes.Repeat(data[:1], 4096)) {
		t.Fatal("partial file", err)
	}
	if err = CreatePrivateExclusive(path, []byte("other")); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	if current, err := os.ReadFile(path); err != nil || !bytes.Equal(data, current) {
		t.Fatal("file overwritten", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	if err := WritePrivateSync(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if current, err := os.ReadFile(path); err != nil || string(current) != "new" {
		t.Fatal("replacement failed", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary file left behind", entries, err)
	}
}

func TestWriteAtomicSyncValidatesBeforeReplacing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script")
	if err := WritePrivate(path, []byte("before")); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("validation failed")
	var previous string
	for _, want := range []error{rejected, nil} {
		err := WriteAtomicSync(path, []byte("next"), 0o700, func(temp string) error {
			if filepath.Dir(temp) != dir || temp == path || temp == previous {
				t.Fatal(temp)
			}
			previous = temp
			if info, err := os.Stat(temp); err != nil || info.Mode().Perm() != 0o700 {
				t.Fatal(info, err)
			}
			if data, err := os.ReadFile(temp); err != nil || string(data) != "next" {
				t.Fatal(string(data), err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "before" {
				t.Fatal("published before validation", err)
			}
			return want
		})
		if !errors.Is(err, want) {
			t.Fatal(err)
		}
		if _, err := os.Stat(previous); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("temporary file left behind", err)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "next" {
		t.Fatal(string(data), err)
	}
}

func TestSyncedWritesRequireAnOpenableDirectoryBeforePublication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings")
	if err := WritePrivate(path, []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("directory read permission is not enforced for this account")
	}
	if err := WritePrivateSync(path, []byte("replacement")); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "original" {
		t.Fatal("unconfirmed write replaced the original", err)
	}
	other := filepath.Join(dir, "new")
	if err := CreatePrivateExclusive(other, []byte("replacement")); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("unconfirmed create published a file", err)
	}
}
