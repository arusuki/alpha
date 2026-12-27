package platform

import (
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"project-alpha/internal/fsutil"

	"github.com/mattn/go-sqlite3"
)

// DatabaseVersion identifies the combined schema and persisted event formats.
const DatabaseVersion = 55

//go:embed schema.sql
var schema string

type Database struct {
	SQL       *sql.DB
	Directory string
}

func Now() float64 { return float64(time.Now().UnixNano()) / 1e9 }
func RandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// OpenDatabase initializes a new database or upgrades a stopped service.
func OpenDatabase(directory string, initialize func(*sql.Tx) error) (*Database, error) {
	directory = fsutil.Canonical(directory)
	db, err := connectDatabase(directory, false)
	if err != nil {
		return nil, err
	}
	handle := &Database{SQL: db, Directory: directory}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err == nil {
		switch version {
		case 0:
			err = handle.Transaction(func(tx *sql.Tx) error {
				if err := installPlatform(tx); err != nil || initialize == nil {
					return err
				}
				return initialize(tx)
			})
		case DatabaseVersion:
		default:
			err = upgradeOnStartup(handle)
		}
	}
	if err == nil {
		err = os.Chmod(filepath.Join(directory, "platform.sqlite3"), 0o600)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Database{db, directory}, nil
}

// CreateDatabase initializes a new file exclusively, never an existing database.
func CreateDatabase(directory string, initialize func(*sql.Tx) error) (*Database, error) {
	directory = fsutil.Canonical(directory)
	db, err := connectDatabase(directory, true)
	if err != nil {
		return nil, err
	}
	handle := &Database{SQL: db, Directory: directory}
	err = handle.Transaction(func(tx *sql.Tx) error {
		if err := installPlatform(tx); err != nil || initialize == nil {
			return err
		}
		return initialize(tx)
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return handle, nil
}

func connectDatabase(directory string, createOnly bool) (*sql.DB, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(directory, "platform.sqlite3")
	if createOnly {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
	}
	u := url.URL{Scheme: "file", Path: path}
	conn, err := sql.Open("sqlite3", u.String()+"?_busy_timeout=15000&_foreign_keys=on&_journal_mode=WAL&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	return conn, nil
}

func installPlatform(tx *sql.Tx) error {
	var empty bool
	if err := tx.QueryRow("SELECT user_version=0 AND NOT EXISTS (SELECT 1 FROM sqlite_master) FROM pragma_user_version").Scan(&empty); err != nil {
		return err
	}
	if !empty {
		return fmt.Errorf("database is not empty; existing data preserved")
	}
	if _, err := tx.Exec(schema + archiveSchema); err != nil {
		return err
	}
	_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", DatabaseVersion))
	return err
}

func upgradeOnStartup(db *Database) error {
	_, role, err := db.DatabaseState()
	if err != nil {
		return err
	}
	lock, err := db.LockService()
	if err != nil {
		return fmt.Errorf("database upgrade requires the service to be stopped: %w", err)
	}
	defer lock.Close()
	return db.Transaction(func(tx *sql.Tx) error {
		return upgradeDatabase(tx, db.Directory, role)
	})
}

// Rows consumes a Query result and closes the cursor before returning.
func Rows(rs *sql.Rows, err error) ([]object, error) {
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	cols, err := rs.Columns()
	if err != nil {
		return nil, err
	}
	out := []object{}
	for rs.Next() {
		values := make([]any, len(cols))
		pointers := make([]any, len(cols))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err = rs.Scan(pointers...); err != nil {
			return nil, err
		}
		row := object{}
		for i, col := range cols {
			if b, ok := values[i].([]byte); ok {
				row[col] = string(b)
			} else {
				row[col] = values[i]
			}
		}
		out = append(out, row)
	}
	return out, rs.Err()
}

func Audit(tx *sql.Tx, actor, action, detail string) error {
	_, err := tx.Exec("INSERT INTO audit(at,actor,action,detail) VALUES(?,?,?,?)", Now(), actor, action, detail)
	return err
}

func (d *Database) Audit(actor, action, detail string) error {
	return d.Transaction(func(tx *sql.Tx) error {
		return Audit(tx, actor, action, detail)
	})
}

func (d *Database) Transaction(fn func(*sql.Tx) error) error {
	tx, err := d.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func IsConstraint(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && e.Code == sqlite3.ErrConstraint
}
