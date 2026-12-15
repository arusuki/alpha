package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// Stop while the worker is still returning the overview. The completion
// writer must see cancelling until it durably publishes cancelled.
type stopDuringOverview struct {
	Records
	stop func() error
}

func (r stopDuringOverview) Query(string, string, map[string]json.RawMessage) (object, error) {
	return object{"revision": 1}, r.stop()
}

func TestStopDuringOverviewPreservesCancelling(t *testing.T) {
	db, err := openDatabase(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.SQL.Close()
	if _, err := db.SQL.Exec(`INSERT INTO users VALUES('user','administrator','unused','admin',1,0);
	INSERT INTO agent_sessions(id,user_id,title,status,created_at,updated_at,snapshot_id,provider,model)
	VALUES('session','user','title','queued',0,0,'snapshot','completions','test')`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &Manager{db: NewStore(db), active: "session", cancel: cancel}
	a.records = stopDuringOverview{stop: func() error {
		_, err := a.stop("session", "user")
		return err
	}}
	if err := a.run(ctx, "session", "user", "administrator", Config{}, nil, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped analysis returned %v", err)
	}
	row, err := a.session("session", "user")
	if err != nil {
		t.Fatal(err)
	}
	if row["status"] != "cancelling" {
		t.Fatalf("overview overwrote cancellation with %v", row["status"])
	}
}
