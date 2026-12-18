package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

type snapshotWriteRow struct {
	path, parent string
	position     int
	value        string
	identity     any
}

type snapshotWrite struct {
	result   *Snapshot
	metadata string
	rows     []snapshotWriteRow
	removed  []string
}

func (write *snapshotWrite) remove(n *Node) {
	write.removed = append(write.removed, n.Path)
	for _, child := range n.Children {
		write.remove(child)
	}
}

func (write *snapshotWrite) add(n *Node, parent string, position int, identity InodeRecord) error {
	value := *n
	value.Children = nil
	raw, err := json.Marshal(&value)
	if err != nil {
		return err
	}
	row := snapshotWriteRow{path: n.Path, parent: parent, position: position, value: string(raw)}
	if identity.Path != "" {
		raw, err := json.Marshal(identity)
		if err != nil {
			return err
		}
		row.identity = string(raw)
	}
	write.rows = append(write.rows, row)
	return nil
}

func branchIdentities(records []InodeRecord, path string) map[string]InodeRecord {
	index := map[string]InodeRecord{}
	for _, r := range records {
		if path == "@root" || within(r.Path, path) || within(path, r.Path) {
			index[r.Path] = r
		}
	}
	return index
}

// Compute and encode the delta before acquiring the SQLite writer lock.
func prepareSnapshotWrite(ctx context.Context, path string, previous, result *Snapshot) (*snapshotWrite, error) {
	var before *Node
	var prior map[string]InodeRecord
	if previous == nil {
		path = result.Tree.Path
	} else {
		before = previous.Tree
		if findSnapshotNode(before, path) == nil {
			return nil, fmt.Errorf("目录记录不存在：%s", path)
		}
		prior = branchIdentities(previous.Accounting, path)
	}
	identities := branchIdentities(result.Accounting, path)
	metadata := *result
	metadata.Tree, metadata.Accounting = nil, nil
	raw, err := json.Marshal(&metadata)
	if err != nil {
		return nil, err
	}
	write := &snapshotWrite{result: result, metadata: string(raw)}
	// The only child list that can change is inside the selected subtree.
	// Ancestors retain their children in place and only need updated totals.
	var diff func(*Node, *Node, string, int, bool, bool) error
	diff = func(old, n *Node, parent string, position int, moved, inside bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if moved || prior[n.Path] != identities[n.Path] || !sameStoredNode(old, n) {
			if err := write.add(n, parent, position, identities[n.Path]); err != nil {
				return err
			}
		}
		inside = inside || n.Path == path
		var positions map[string]int
		if old != nil && inside && len(old.Children) > 0 {
			positions = make(map[string]int, len(old.Children))
			for i, child := range old.Children {
				positions[child.Path] = i
			}
		}
		for i, child := range n.Children {
			if !inside && !within(path, child.Path) {
				continue
			}
			var prev *Node
			j, found := positions[child.Path]
			if !inside {
				j, found = i, true
			}
			if found {
				prev = old.Children[j]
				delete(positions, child.Path)
			}
			if err := diff(prev, child, n.Path, i, i != j, inside); err != nil {
				return err
			}
		}
		for _, i := range positions {
			write.remove(old.Children[i])
		}
		return nil
	}
	if err := diff(before, result.Tree, "", 0, false, false); err != nil {
		return nil, err
	}
	return write, ctx.Err()
}

const snapshotWriteBatch = 128 // 768 bind parameters, below SQLite's 999 minimum.

func (write *snapshotWrite) store(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_records(job_id,revision,root_path,metadata) VALUES(?,?,?,?)
 ON CONFLICT(job_id) DO UPDATE SET revision=excluded.revision,metadata=excluded.metadata`, id, write.result.Revision, write.result.Tree.Path, write.metadata); err != nil {
		return err
	}
	const insert = `INSERT INTO snapshot_nodes(job_id,path,parent,position,value,identity) VALUES `
	const conflict = ` ON CONFLICT(job_id,path) DO UPDATE SET parent=excluded.parent,position=excluded.position,value=excluded.value,identity=excluded.identity`
	queryFor := func(count int) string {
		return insert + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?),", count), ",") + conflict
	}
	var batch *sql.Stmt
	if len(write.rows) >= snapshotWriteBatch {
		var err error
		batch, err = tx.PrepareContext(ctx, queryFor(snapshotWriteBatch))
		if err != nil {
			return err
		}
		defer batch.Close()
	}
	for start := 0; start < len(write.rows); start += snapshotWriteBatch {
		rows := write.rows[start:min(start+snapshotWriteBatch, len(write.rows))]
		args := make([]any, 0, 6*len(rows))
		for _, row := range rows {
			args = append(args, id, row.path, row.parent, row.position, row.value, row.identity)
		}
		var err error
		if len(rows) == snapshotWriteBatch {
			_, err = batch.ExecContext(ctx, args...)
		} else {
			_, err = tx.ExecContext(ctx, queryFor(len(rows)), args...)
		}
		if err != nil {
			return err
		}
	}
	for start := 0; start < len(write.removed); start += snapshotWriteBatch {
		paths := write.removed[start:min(start+snapshotWriteBatch, len(write.removed))]
		args := make([]any, 1, len(paths)+1)
		args[0] = id
		for _, path := range paths {
			args = append(args, path)
		}
		query := "DELETE FROM snapshot_nodes WHERE job_id=? AND path IN (" + strings.TrimSuffix(strings.Repeat("?,", len(paths)), ",") + ")"
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}
