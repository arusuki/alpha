package fsutil

import (
	"errors"
	"os"
	"path/filepath"
)

func writeTemp(path string, data []byte, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return "", err
	}
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(f.Name()))
	}
	return f.Name(), nil
}

func syncParent(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func publish(temp, path string) error {
	if err := os.Rename(temp, path); err != nil {
		return errors.Join(err, os.Remove(temp))
	}
	return nil
}

// WriteAtomicSync validates a closed temporary file before publication.
// A parent sync error is reported after the new file has been published.
func WriteAtomicSync(path string, data []byte, mode os.FileMode, validate func(string) error) error {
	temp, err := writeTemp(path, data, mode)
	if err != nil {
		return err
	}
	if validate != nil {
		if err := validate(temp); err != nil {
			return errors.Join(err, os.Remove(temp))
		}
	}
	if err := publish(temp, path); err != nil {
		return err
	}
	return syncParent(path)
}

// WritePrivate atomically replaces a private file.
func WritePrivate(path string, data []byte) error {
	temp, err := writeTemp(path, data, 0o600)
	if err != nil {
		return err
	}
	return publish(temp, path)
}

// WritePrivateSync also persists the rename in the containing directory.
func WritePrivateSync(path string, data []byte) error {
	if err := WritePrivate(path, data); err != nil {
		return err
	}
	return syncParent(path)
}

// CreatePrivateExclusive publishes a complete private file without replacing
// another creator's file. Callers can read the winner on os.ErrExist.
func CreatePrivateExclusive(path string, data []byte) error {
	temp, err := writeTemp(path, data, 0o600)
	if err != nil {
		return err
	}
	err = os.Link(temp, path)
	cleanup := os.Remove(temp)
	if err != nil {
		return errors.Join(err, cleanup)
	}
	return errors.Join(cleanup, syncParent(path))
}
