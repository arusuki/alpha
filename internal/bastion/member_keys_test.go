package bastion

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
)

func TestMultipleKeyRotationRetriesRevocationAndDeletion(t *testing.T) {
	h, _, m := fixture(t)
	ctx := context.Background()
	pool := map[string]bool{}
	failRemove := true
	h.RemoteCommand = func(_ context.Context, _ ShareNode, req CommandRequest) (CommandReply, error) {
		switch req.Operation {
		case "ensure":
			for _, key := range req.Keys {
				pool[key] = true
			}
		case "remove":
			if failRemove {
				return CommandReply{}, errors.New("offline")
			}
			delete(pool, req.Key)
		}
		return CommandReply{}, nil
	}
	queue := func(*sql.Tx) error { return nil }
	both := testKey + "\n" + managerTestKey
	if err := h.ChangeMemberKeys(m.ID, both, queue); err != nil {
		t.Fatal(err)
	}
	if err := h.Apply(ctx, m.ID, false); err != nil || len(pool) != 2 {
		t.Fatalf("initial: %v %v", pool, err)
	}
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, queue); err != nil {
		t.Fatal(err)
	}
	if err := h.Apply(ctx, m.ID, false); err == nil {
		t.Fatal("ignored failed revoke")
	}
	var pending int
	if err := h.DB.SQL.QueryRow("SELECT count(*) FROM member_key_revocations WHERE member_id=?", m.ID).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("lost pending revoke: %d %v", pending, err)
	}
	// Another edit before retry must retain the earlier revoke journal.
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, queue); err != nil {
		t.Fatal(err)
	}
	if err := h.SyncKeys(ctx); err == nil {
		t.Fatal("batch sync ignored failed revoke")
	}
	if err := h.DB.SQL.QueryRow("SELECT count(*) FROM member_key_revocations WHERE member_id=?", m.ID).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("batch sync lost pending revoke: %d %v", pending, err)
	}
	failRemove = false
	if err := h.SyncKeys(ctx); err != nil || len(pool) != 1 || !pool[managerTestKey] {
		t.Fatalf("retry: %v %v", pool, err)
	}
	if _, err := h.DB.SQL.Exec("UPDATE members SET status='deleting' WHERE id=?", m.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Apply(ctx, m.ID, true); err != nil || len(pool) != 0 {
		t.Fatalf("delete: %v %v", pool, err)
	}
}

func TestKeyCommandsReleaseDatabaseAndPoolLock(t *testing.T) {
	h, _, m := fixture(t)
	entry := strings.Repeat("e", 32)
	var calls []string
	h.RemoteCommand = func(ctx context.Context, _ ShareNode, req CommandRequest) (CommandReply, error) {
		calls = append(calls, req.Operation)
		if !h.mu.TryLock() {
			return CommandReply{}, errors.New("pool locked during SSH")
		}
		h.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		var count int
		if err := h.DB.SQL.QueryRowContext(ctx, "SELECT count(*) FROM members").Scan(&count); err != nil {
			return CommandReply{}, err
		}
		if _, err := h.DB.SQL.ExecContext(ctx, "UPDATE members SET username=username WHERE id=?", m.ID); err != nil {
			return CommandReply{}, err
		}
		return CommandReply{Keys: map[string]string{entry: managerTestKey}}, nil
	}
	if err := h.SyncKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := h.cleanFreeKey(t.Context(), "node-a", entry, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := h.Apply(t.Context(), m.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := h.Apply(t.Context(), m.ID, true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"ensure", "inspect", "clean", "ensure", "remove", "remove"}) {
		t.Fatal(calls)
	}
}

func TestKeyRotationDuringSlowSync(t *testing.T) {
	h, _, m := fixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	remote := map[string]bool{}
	h.RemoteCommand = func(ctx context.Context, _ ShareNode, req CommandRequest) (CommandReply, error) {
		switch req.Operation {
		case "ensure":
			if req.Keys[0] == testKey {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return CommandReply{}, ctx.Err()
				}
			}
			for _, key := range req.Keys {
				remote[key] = true
			}
		case "remove":
			delete(remote, req.Key)
		}
		return CommandReply{}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.SyncKeys(ctx) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("no SSH", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := <-done; err == nil {
		t.Fatal("accepted superseded key set")
	}
	checkPendingRevocation(t, h, m.ID)
	if err := h.SyncKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	if remote[testKey] || !remote[managerTestKey] {
		t.Fatal(remote)
	}
	if a, err := h.Access(m.ID); err != nil || a.KeyState != "ready" {
		t.Fatal(a, err)
	}
}

func checkPendingRevocation(t *testing.T, h *Handler, id string) {
	t.Helper()
	var key string
	if err := h.DB.SQL.QueryRow("SELECT public_key FROM member_key_revocations WHERE member_id=?", id).Scan(&key); err != nil || key != testKey {
		t.Fatal(key, err)
	}
	if a, err := h.Access(id); err != nil || a.KeyState != "pending" {
		t.Fatal(a, err)
	}
}

func TestKeyCommitFailurePreservesRetry(t *testing.T) {
	h, _, m := fixture(t)
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DB.SQL.Exec("CREATE TRIGGER fail_ready BEFORE UPDATE OF key_state ON member_access WHEN NEW.key_state='ready' BEGIN SELECT RAISE(ABORT,'commit failed'); END"); err != nil {
		t.Fatal(err)
	}
	removed := 0
	h.RemoteCommand = func(_ context.Context, _ ShareNode, req CommandRequest) (CommandReply, error) {
		if req.Operation == "remove" {
			removed++
		}
		return CommandReply{}, nil
	}
	if err := h.SyncKeys(t.Context()); err == nil {
		t.Fatal("missed failed commit")
	}
	checkPendingRevocation(t, h, m.ID)
	if _, err := h.DB.SQL.Exec("DROP TRIGGER fail_ready"); err != nil {
		t.Fatal(err)
	}
	if err := h.SyncKeys(t.Context()); err != nil || removed != 2 {
		t.Fatal(removed, err)
	}
	var pending int
	if err := h.DB.SQL.QueryRow("SELECT count(*) FROM member_key_revocations").Scan(&pending); err != nil || pending != 0 {
		t.Fatal(pending, err)
	}
}

func TestCleanKeyRechecksNewReference(t *testing.T) {
	h, _, m := fixture(t)
	entry := strings.Repeat("f", 32)
	cleaned := false
	h.RemoteCommand = func(_ context.Context, _ ShareNode, req CommandRequest) (CommandReply, error) {
		if req.Operation != "inspect" {
			cleaned = true
			return CommandReply{}, nil
		}
		err := h.ChangeMemberKeys(m.ID, managerTestKey, func(*sql.Tx) error { return nil })
		return CommandReply{Keys: map[string]string{entry: managerTestKey}}, err
	}
	err := h.cleanFreeKey(t.Context(), "node-a", entry, "admin")
	var api *httpapi.Error
	if !errors.As(err, &api) || api.Status != 409 || cleaned {
		t.Fatal(cleaned, err)
	}
}

func TestKeyRemovalRejectsConflictingReferences(t *testing.T) {
	h, _, m := fixture(t)
	store := &members.Store{Database: h.DB}
	invite, err := store.CreateInvitation("test", 1, "admin", members.NodePermissions{AllNodes: true, NodeIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	register := func() error {
		_, err := store.RegisterWith(members.Registration{Password: "Member-password-123", Username: "bob", SSHKey: testKey, InvitationCode: invite.Code, SchemaRevision: 1, Profile: map[string]json.RawMessage{}}, h.Reserve)
		return err
	}
	edit := func(key string) error { return h.ChangeMemberKeys(m.ID, key, func(*sql.Tx) error { return nil }) }
	if err := edit(managerTestKey); err != nil {
		t.Fatal(err)
	}
	var registration, rotation error
	h.RemoteCommand = func(_ context.Context, _ ShareNode, req CommandRequest) (CommandReply, error) {
		if req.Operation == "remove" {
			registration = register()
			rotation = edit(testKey)
			return CommandReply{}, errors.New("lost response")
		}
		return CommandReply{}, nil
	}
	if err := h.SyncKeys(t.Context()); err == nil {
		t.Fatal("ignored SSH failure")
	}
	for _, err := range []error{registration, rotation} {
		var api *httpapi.Error
		if !errors.As(err, &api) || api.Status != 409 {
			t.Fatal(err)
		}
	}
	checkPendingRevocation(t, h, m.ID)
	if err := register(); err != nil {
		t.Fatal("reservation leaked or quota consumed", err)
	}
	if err := h.SyncKeys(t.Context()); err != nil {
		t.Fatal("removed a newly shared key", err)
	}
}

func TestKeyPublicationKeepsInvitationAndRejectsRevival(t *testing.T) {
	h, network, m := fixture(t)
	if err := h.Apply(t.Context(), m.ID, false); err != nil {
		t.Fatal(err)
	}
	before, err := h.Access(m.ID)
	if err != nil || before.KeyState != "ready" || before.InviteID == "" {
		t.Fatal(before, err)
	}
	fail := errors.New("queue unavailable")
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, func(*sql.Tx) error { return fail }); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if a, err := h.Access(m.ID); err != nil || a != before {
		t.Fatal("failed change leaked", a, err)
	}
	queue := func(*sql.Tx) error { return nil }
	if err := h.ChangeMemberKeys(m.ID, managerTestKey, queue); err != nil {
		t.Fatal(err)
	}
	if a, err := h.Access(m.ID); err != nil || a.KeyState != "pending" || a.InviteID != before.InviteID || a.TailscaleID != before.TailscaleID {
		t.Fatal(a, err)
	}
	if err := h.Apply(t.Context(), m.ID, false); err != nil || network.created != 1 {
		t.Fatal("rotation created an invitation", network.created, err)
	}
	if err := h.Apply(t.Context(), m.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := h.ChangeMemberKeys(m.ID, testKey, queue); err == nil {
		t.Fatal("revoked key was requeued")
	}
	if a, err := h.Access(m.ID); err != nil || a.KeyState != "deleted" {
		t.Fatal(a, err)
	}
}

func TestIgnoredKeyWriteDoesNotPublishRevocation(t *testing.T) {
	h, _, m := fixture(t)
	before, err := h.Access(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.DB.SQL.Exec("CREATE TRIGGER skip_key BEFORE UPDATE OF ssh_public_key ON members BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	err = h.ChangeMemberKeys(m.ID, managerTestKey, func(*sql.Tx) error {
		t.Fatal("scheduled key propagation for an uncommitted update")
		return nil
	})
	var api *httpapi.Error
	if !errors.As(err, &api) || api.Status != 409 {
		t.Fatal("unconfirmed write accepted", err)
	}
	var count int
	if err := h.DB.SQL.QueryRow("SELECT count(*) FROM member_key_revocations").Scan(&count); err != nil || count != 0 {
		t.Fatal("revocation journal changed", count, err)
	}
	if after, err := h.Access(m.ID); err != nil || after != before {
		t.Fatal("assignment changed", after, err)
	}
	items, err := h.assignments()
	if err != nil || len(items) != 1 || items[0]["username"] != m.Username || items[0]["member_status"] != "active" {
		t.Fatal("missing assignment identity", items, err)
	}
	for _, private := range []string{"invite_before", "ssh_public_key", "profile", "password_hash", "resource_token_hash"} {
		if _, ok := items[0][private]; ok {
			t.Fatal("assignment exposed private field", private)
		}
	}
}

func TestAccessCloseDrainsAndRejectsAllocation(t *testing.T) {
	h, _, m := fixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h.RemoteCommand = func(context.Context, ShareNode, CommandRequest) (CommandReply, error) {
		close(started)
		<-release
		return CommandReply{}, nil
	}
	done := make(chan error, 1)
	go func() { done <- h.Apply(t.Context(), m.ID, false) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatal("command failed before delivery", err)
	case <-time.After(5 * time.Second):
		t.Fatal("delivery not started")
	}
	stopped := make(chan struct{})
	go func() {
		h.Close()
		close(stopped)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.accessJobs.mu.Lock()
		closing := h.accessJobs.closed
		h.accessJobs.mu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("admission remained open")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-stopped:
		t.Fatal("close returned before delivery")
	default:
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not finish")
	}
	if _, err := h.DB.SQL.Exec("UPDATE member_access SET tailscale_id=NULL WHERE member_id=?", m.ID); err != nil {
		t.Fatal(err)
	}
	var api *httpapi.Error
	if err := h.Apply(t.Context(), m.ID, false); !errors.As(err, &api) || api.Status != 503 {
		t.Fatalf("admitted after close: %v", err)
	}
	if a, err := h.Access(m.ID); err != nil || a.TailscaleID != "" {
		t.Fatalf("allocated after close: %+v %v", a, err)
	}
}
