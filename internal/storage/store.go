package storage

import (
	"database/sql"
	_ "embed"
	"regexp"
	"strings"
	"unicode/utf8"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

//go:embed schema.sql
var schema string

// Initialize creates the worker's ownership tables.
func Initialize(tx *sql.Tx) error {
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	return platform.InstallRootlessOwners(tx)
}

type object = map[string]any

var containerPattern = regexp.MustCompile("^[a-f0-9]{64}$")

func setOwner(d *platform.Database, cid, owner, actor string) error {
	if !containerPattern.MatchString(cid) || utf8.RuneCountInString(owner) > 100 {
		return httpapi.NewError(400, "容器标识或所属用户无效")
	}
	return d.Transaction(func(tx *sql.Tx) error {
		if err := d.SetContainerOwner(tx, cid, strings.TrimSpace(owner)); err != nil {
			if platform.IsConstraint(err) {
				return httpapi.NewError(409, "归属修改失败：每用户每节点最多一个容器；已领养容器需先回收。"+err.Error())
			}
			return err
		}
		return platform.Audit(tx, actor, "container.owner", cid+" / "+owner)
	})
}
