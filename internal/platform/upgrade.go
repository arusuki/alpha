package platform

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
)

// OpenExistingDatabase never initializes an empty or missing data directory.
// Callers performing updates must hold LockService for the entire operation.
func OpenExistingDatabase(directory string, readOnly bool) (*Database, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(directory, "platform.sqlite3")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database must be a regular file: %s", path)
	}
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite3", u.String()+"?mode="+mode+"&_busy_timeout=15000&_foreign_keys=on&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Database{SQL: db, Directory: directory}, nil
}

// DatabaseState validates persisted identity and the supported upgrade range.
func (d *Database) DatabaseState() (version int, role string, err error) {
	return databaseState(d.SQL, true)
}

// DatabaseIdentity reads the fixed bootstrap identity without interpreting the
// schema. Only the target release may decide whether it can upgrade this data.
func (d *Database) DatabaseIdentity() (version int, role string, err error) {
	return databaseState(d.SQL, false)
}

func databaseState(db *sql.DB, validateVersion bool) (version int, role string, err error) {
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return
	}
	if validateVersion {
		if _, err = databaseUpgradePlan(version); err != nil {
			return
		}
	}
	role, _, err = serviceIdentity(db)
	return
}

// BackupDatabase uses SQLite's snapshot machinery so committed WAL pages are
// included. The destination must not exist; the source is never replaced.
func (d *Database) BackupDatabase(destination string) error {
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		return fmt.Errorf("backup already exists: %s", destination)
	}
	if _, err := d.SQL.Exec("VACUUM INTO ?", destination); err != nil {
		return err
	}
	if err := os.Chmod(destination, 0o600); err != nil {
		return err
	}
	f, err := os.Open(destination)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = f.Sync(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(destination))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// DatabaseTarget binds the service's file checks to the identity in the migration transaction.
type DatabaseTarget struct {
	Role       string
	CheckFiles func(directory, role, instanceID string) error
}

// SQLite may need to roll back an interrupted write before the first read.
// Only startup can retry initialization of an empty database.
func (target DatabaseTarget) PrepareStartup(directory string) error {
	db, err := OpenExistingDatabase(directory, false)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var version int
	var populated bool
	if db != nil {
		defer db.SQL.Close()
		if err := db.SQL.QueryRow("SELECT user_version, EXISTS (SELECT 1 FROM sqlite_master) FROM pragma_user_version").Scan(&version, &populated); err != nil {
			return err
		}
	}
	if version == 0 && !populated {
		if target.CheckFiles != nil {
			return target.CheckFiles(directory, target.Role, "")
		}
		return nil
	}
	if _, err := databaseUpgradePlan(version); err != nil {
		return err
	}
	if _, err := db.CheckMode(target.Role); err != nil {
		return err
	}
	if version == DatabaseVersion {
		return nil
	}
	return target.Upgrade(directory, nil, nil)
}

// Upgrade uses the same transaction as normal startup, but never creates
// a database. A supplied lock can be inherited by a release's migration process.
// beforeCommit validates the release deployment while database changes can
// still be rolled back. Database-only maintenance passes nil.
func (target DatabaseTarget) Upgrade(directory string, lock *os.File, beforeCommit func() error) error {
	db, err := OpenExistingDatabase(directory, false)
	if err != nil {
		return err
	}
	defer db.SQL.Close()
	if lock == nil {
		lock, err = db.LockService()
		if err != nil {
			return fmt.Errorf("database upgrade requires the service to be stopped: %w", err)
		}
		defer lock.Close()
	} else {
		actual, e := lock.Stat()
		if e != nil {
			return e
		}
		expected, e := os.Stat(filepath.Join(db.Directory, "service.lock"))
		if e != nil {
			return e
		}
		if !os.SameFile(actual, expected) {
			return fmt.Errorf("inherited lock does not belong to this data directory")
		}
		if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
			return e
		}
	}
	return db.Transaction(func(tx *sql.Tx) error {
		if err := target.upgradeDatabase(tx, db.Directory); err != nil {
			return err
		}
		if beforeCommit != nil {
			return beforeCommit()
		}
		return nil
	})
}

func (target DatabaseTarget) upgradeDatabase(tx *sql.Tx, directory string) error {
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	plan, err := databaseUpgradePlan(version)
	if err != nil {
		return err
	}
	current, instanceID, err := scanIdentity(tx.QueryRow("SELECT mode,instance_id FROM service_identity"))
	if err != nil {
		return err
	}
	if target.Role != current {
		return fmt.Errorf("data directory belongs to %s, not %s", current, target.Role)
	}
	if target.CheckFiles != nil {
		if err := target.CheckFiles(directory, current, instanceID); err != nil {
			return err
		}
	}
	if len(plan) == 0 {
		return nil
	}
	for _, step := range plan {
		if err = step.apply(tx, directory, current, instanceID); err != nil {
			return fmt.Errorf("database upgrade %d → %d failed; existing data preserved: %w", step.From, step.To, err)
		}
	}
	rows, err := tx.Query("PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	broken := rows.Next()
	rowErr := rows.Err()
	rows.Close()
	if rowErr != nil {
		return rowErr
	}
	if broken {
		return fmt.Errorf("database upgrade foreign key check failed; existing data preserved")
	}
	var integrity string
	if err = tx.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("database upgrade integrity check failed: %s", integrity)
	}
	if err = Audit(tx, "alpha-updater", "database.upgrade", fmt.Sprintf("%d -> %d", version, DatabaseVersion)); err != nil {
		return fmt.Errorf("database upgrade audit failed; existing data preserved: %w", err)
	}
	_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", DatabaseVersion))
	return err
}
