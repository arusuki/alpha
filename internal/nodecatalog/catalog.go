// Package nodecatalog owns the control's node directory and connection tokens.
package nodecatalog

import (
	"database/sql"
	"fmt"

	"project-alpha/internal/credentials"
	"project-alpha/internal/httpapi"
)

type Node struct {
	Kind       string  `json:"kind"`
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	URL        string  `json:"url"`
	InternalIP string  `json:"internal_ip"`
	Token      string  `json:"-"`
	CreatedAt  float64 `json:"created_at"`
}

type Catalog struct {
	DB                    *sql.DB
	Directory, InstanceID string
}

const keyFile = "cluster-nodes.key"

func Initialize(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE cluster_nodes (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, url TEXT NOT NULL UNIQUE,
 token TEXT NOT NULL, created_at REAL NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('worker','registry')),
 internal_ip TEXT NOT NULL, CHECK((kind='worker' AND length(internal_ip)>0) OR (kind='registry' AND internal_ip=''))
 )`)
	return err
}

func (c Catalog) purpose(id string) string {
	return fmt.Sprintf("control/%q/cluster_nodes/%q/token", c.InstanceID, id)
}

func (c Catalog) decrypt(id, encrypted string) (string, error) {
	return credentials.Decrypt(c.Directory, keyFile, c.purpose(id), encrypted)
}

func (n *Node) columns() []any {
	return []any{&n.ID, &n.Name, &n.URL, &n.CreatedAt, &n.Kind, &n.InternalIP, &n.Token}
}

func scanNode(row *sql.Row) (Node, error) {
	var n Node
	err := row.Scan(n.columns()...)
	if err == sql.ErrNoRows {
		return Node{}, httpapi.NewError(404, "节点不存在")
	}
	return n, err
}

func (c Catalog) Get(id string) (Node, error) {
	n, err := scanNode(c.DB.QueryRow("SELECT id,name,url,created_at,kind,internal_ip,token FROM cluster_nodes WHERE id=?", id))
	if err != nil {
		return Node{}, err
	}
	n.Token, err = c.decrypt(n.ID, n.Token)
	return n, err
}

func (c Catalog) GetMeta(id string) (Node, error) {
	return scanNode(c.DB.QueryRow("SELECT id,name,url,created_at,kind,internal_ip,'' FROM cluster_nodes WHERE id=?", id))
}

const (
	selectMeta  = "SELECT id,name,url,created_at,kind,internal_ip,'' FROM cluster_nodes WHERE (?='' OR kind=?) ORDER BY created_at,id"
	selectNodes = "SELECT id,name,url,created_at,kind,internal_ip,token FROM cluster_nodes WHERE (?='' OR kind=?) ORDER BY created_at,id"
)

func scanNodes(rows *sql.Rows, err error) ([]Node, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Node{}
	for rows.Next() {
		var n Node
		if err := rows.Scan(n.columns()...); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (c Catalog) ListMeta(kind string) ([]Node, error) {
	return scanNodes(c.DB.Query(selectMeta, kind, kind))
}

func WorkerMeta(tx *sql.Tx) ([]Node, error) {
	return scanNodes(tx.Query("SELECT id,name,url,created_at,kind,internal_ip,'' FROM cluster_nodes WHERE kind='worker' ORDER BY created_at,id"))
}

func (c Catalog) List(kind string) ([]Node, error) {
	return c.open(scanNodes(c.DB.Query(selectNodes, kind, kind)))
}

// ListTx loads worker credentials in the same snapshot as their resources.
func (c Catalog) ListTx(tx *sql.Tx) ([]Node, error) {
	return c.open(scanNodes(tx.Query("SELECT id,name,url,created_at,kind,internal_ip,token FROM cluster_nodes WHERE kind='worker' ORDER BY created_at,id")))
}

func (c Catalog) open(nodes []Node, err error) ([]Node, error) {
	if err != nil {
		return nil, err
	}
	for i, n := range nodes {
		nodes[i].Token, err = c.decrypt(n.ID, n.Token)
		if err != nil {
			return nil, err
		}
	}
	return nodes, nil
}

func WorkerIDs(tx *sql.Tx) ([]string, error) {
	workers, err := WorkerMeta(tx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(workers))
	for i, n := range workers {
		ids[i] = n.ID
	}
	return ids, nil
}

// A replacement key of the right length must not authorize writes.
func (c Catalog) verifyKey(tx *sql.Tx, target string) error {
	var id, encoded string
	err := tx.QueryRow("SELECT id,token FROM cluster_nodes WHERE (?='' OR id=?) ORDER BY id LIMIT 1", target, target).Scan(&id, &encoded)
	if err == sql.ErrNoRows {
		return httpapi.NewError(404, "节点不存在")
	}
	if err != nil {
		return err
	}
	_, err = c.decrypt(id, encoded)
	return err
}

func (c Catalog) Insert(tx *sql.Tx, n Node) error {
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM cluster_nodes").Scan(&count); err != nil {
		return err
	}
	if count >= 128 {
		return httpapi.NewError(409, "最多可添加 128 个节点")
	}
	if count > 0 {
		if err := c.verifyKey(tx, ""); err != nil {
			return err
		}
	}
	encoded, err := credentials.Encrypt(c.Directory, keyFile, c.purpose(n.ID), n.Token, count > 0)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO cluster_nodes VALUES(?,?,?,?,?,?,?)", n.ID, n.Name, n.URL, encoded, n.CreatedAt, n.Kind, n.InternalIP)
	return err
}

func (c Catalog) Update(tx *sql.Tx, n Node) error {
	if err := c.verifyKey(tx, n.ID); err != nil {
		return err
	}
	encoded, err := credentials.Encrypt(c.Directory, keyFile, c.purpose(n.ID), n.Token, true)
	if err != nil {
		return err
	}
	return changed(tx.Exec("UPDATE cluster_nodes SET name=?,url=?,token=?,internal_ip=? WHERE id=?", n.Name, n.URL, encoded, n.InternalIP, n.ID))
}

func (c Catalog) Delete(tx *sql.Tx, id string) error {
	if err := c.verifyKey(tx, id); err != nil {
		return err
	}
	return changed(tx.Exec("DELETE FROM cluster_nodes WHERE id=?", id))
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("节点目录写入影响了 %d 条记录，预期一条", count)
	}
	return nil
}
