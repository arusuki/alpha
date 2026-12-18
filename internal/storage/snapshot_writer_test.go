package storage

import (
	"context"
	"fmt"
	"testing"

	"project-alpha/internal/httpapi"
)

func TestSnapshotWriterRollbackRetryAndIdentityChanges(t *testing.T) {
	db, err := openDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if _, err := db.SQL.Exec("INSERT INTO jobs(id,status,trigger,created_by,created_at,config) VALUES('base','completed','manual','test',1,'{}'),('worker','running','incremental','test',2,'{}')"); err != nil {
		t.Fatal(err)
	}
	base, physical, path := mergeBenchmarkFixture(300)
	branch := physical.Tree.Children[0]
	for i := len(branch.Children); i < 400; i++ {
		branch.Children = append(branch.Children, &Node{Path: fmt.Sprintf("%s/%d", path, i), Kind: "directory", Children: []*Node{}})
	}
	physical.Accounting = []InodeRecord{{Device: 1, Inode: 42, Path: branch.Children[0].Path}}
	merger, err := newDirectoryMerge(base, path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := merger.merge(physical)
	if err != nil {
		t.Fatal(err)
	}
	p := scanWorker{db, "worker", scanPlan{BaseJobID: "base", IncrementalPath: path}}
	ctx := context.Background()
	publish := func(previous, result *Snapshot) error {
		if _, err := db.SQL.Exec("UPDATE jobs SET status='running' WHERE id='worker'"); err != nil {
			return err
		}
		p.plan.BaseRevision = previous.Revision
		return p.publish(ctx, previous, result, object{})
	}
	if err := publish(base, first); err != nil {
		t.Fatal(err)
	}
	// A detached, unchanged subtree with the same identities needs no SQL.
	unchanged, err := prepareSnapshotWrite(ctx, path, first, first)
	if err != nil || len(unchanged.rows) != 0 || len(unchanged.removed) != 0 {
		t.Fatalf("unchanged observation generated writes: %v", err)
	}
	second := *first
	second.Revision++
	reduced := copyNode(branch)
	reduced.Children = reduced.Children[:17]
	reduced.Children[1] = copyNode(reduced.Children[1])
	reduced.Children[1].Name = "changed"
	second.Tree = applyDirectoryReplacement(first.Tree, reduced, map[string]*Node{})
	if _, err := db.SQL.Exec("CREATE TRIGGER fail_commit BEFORE INSERT ON audit WHEN NEW.action='scan.expand' BEGIN SELECT RAISE(ABORT,'reject commit'); END"); err != nil {
		t.Fatal(err)
	}
	if err := publish(first, &second); err == nil {
		t.Fatal("publication should roll back after batch inserts and deletes")
	}
	if job, err := db.job("worker"); err != nil || job["status"] != "running" {
		t.Fatal("failed commit completed the worker", err)
	}
	stored, err := db.readSnapshot("base")
	if err != nil || httpapi.JSONText(stored.Tree) != httpapi.JSONText(first.Tree) || stored.Revision != 1 {
		t.Fatalf("batch rollback changed the record: %v", err)
	}
	if _, err := db.SQL.Exec("DROP TRIGGER fail_commit"); err != nil {
		t.Fatal(err)
	}
	if err := publish(first, &second); err != nil {
		t.Fatal("same publisher could not retry after rollback", err)
	}
	stored, err = db.readSnapshot("base")
	if err != nil || httpapi.JSONText(stored.Tree) != httpapi.JSONText(second.Tree) {
		t.Fatalf("batch deletion or retry corrupted persisted nodes: %v", err)
	}
	// Identity changes cannot be skipped just because all Node pointers and
	// public byte counters are unchanged.
	third := second
	third.Revision++
	third.Accounting = append([]InodeRecord{}, second.Accounting...)
	third.Accounting[0].Inode++
	identityChange, err := prepareSnapshotWrite(ctx, path, &second, &third)
	if err != nil || len(identityChange.rows) != 1 {
		t.Fatalf("identity change did not produce exactly one changed row: %v", err)
	}
	if err := publish(&second, &third); err != nil {
		t.Fatal(err)
	}
	stored, err = db.readSnapshot("base")
	if err != nil || len(stored.Accounting) != 1 || stored.Accounting[0] != third.Accounting[0] {
		t.Fatalf("new inode was not saved: %v", err)
	}
}
