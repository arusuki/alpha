package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"project-alpha/internal/buildinfo"
	"project-alpha/internal/platform"
)

// The installer owns container changes and rollback. This child only validates
// the deployment before committing the database: callers cannot recover Go error
// identities from a failed subprocess and may restart after a database rollback.
func migrateRelease(ctx context.Context, role, directory, binDir string, lock *os.File, docker dockerCommand, out io.Writer) error {
	return platform.UpgradeDatabase(directory, role, lock, func() error {
		if role != "worker" {
			return nil
		}
		if _, err := os.Stat(filepath.Join(binDir, ".alpha-update-pending")); os.IsNotExist(err) {
			// Direct database maintenance has no release installation to complete.
			return nil
		} else if err != nil {
			return err
		}
		stage, err := migrationPayload(binDir, buildinfo.Version, role)
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		db, err := platform.OpenExistingDatabase(directory, true)
		if err != nil {
			return err
		}
		defer db.SQL.Close()
		plan, err := planContainers(ctx, db, stage, docker, out, true)
		if err != nil {
			return err
		}
		if len(plan.Updates) != 0 {
			return errors.New("service containers do not match the target release; bootstrap the target release's alpha-updater and retry the full update")
		}
		return nil
	})
}

// Locate the release by its installed binary hashes, never by stage age or a
// service-plan format. This also works for CLI installs. Extraction uses a new
// private directory; the caller's archive and prepared files remain untouched.
func migrationPayload(binDir, tag, role string) (string, error) {
	if err := ValidateTag(tag); err != nil {
		return "", err
	}
	hashes := map[string]string{}
	for _, file := range binaries(role) {
		hash, err := fileHash(filepath.Join(binDir, file.destination))
		if err != nil {
			return "", err
		}
		hashes[file.source] = hash
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return "", err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".alpha-stage-") {
			continue
		}
		archive := filepath.Join(binDir, entry.Name(), "release.tar.gz")
		stage, err := extractMigrationPayload(binDir, archive, tag, role, hashes)
		if err == nil {
			return stage, nil
		}
		failures = append(failures, err)
	}
	return "", fmt.Errorf("cannot find the installed release's container payload in the staged archive: %w", errors.Join(append([]error{errors.New("matching release package required")}, failures...)...))
}

func extractMigrationPayload(binDir, archive, tag, role string, hashes map[string]string) (stage string, err error) {
	info, err := os.Lstat(archive)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxArchive {
		return "", fmt.Errorf("invalid staged release archive: %s", archive)
	}
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	stage, err = os.MkdirTemp(binDir, ".alpha-migrate-")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(stage)
		}
	}()
	var names []string
	for _, file := range releaseFiles(role) {
		names = append(names, file.source)
	}
	if err = extract(f, stage, "project-alpha_"+tag+"_linux_"+runtime.GOARCH, names); err != nil {
		return stage, err
	}
	p := PreparedUpdate{Stage: stage, Hashes: hashes}
	if err = p.verify(binaries(role)); err != nil {
		return stage, fmt.Errorf("staged archive does not match installed release: %w", err)
	}
	return stage, nil
}
