package registry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"project-alpha/internal/credentials"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/platform"
)

func TestRegistrationRecovery(t *testing.T) {
	db, err := platform.OpenDatabase(t.TempDir(), Initialize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.SQL.Close() })
	s := NewServer(db, "Abcd1234", strings.Repeat("s", 64), nil, false)
	const invitation = "entry-invitation"
	v, err := s.createSession(httptest.NewRecorder(), "/", invitation, json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	submit := func(v *session, body string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		if want != 415 {
			r.Header.Set("Content-Type", "application/json")
		}
		err := s.register(httptest.NewRecorder(), r, v, invitation)
		if want == 200 && err == nil {
			return
		}
		var api *httpapi.Error
		if !errors.As(err, &api) || api.Status != want {
			t.Fatalf("want %d, got %v", want, err)
		}
	}
	submit(v, "{}", 415)
	submit(v, strings.Repeat(" ", 65537), 413)
	submit(v, `{"password":"valid-pass-123","other":true}`, 400)
	submit(v, `{"password":"valid-pass-123","invitation_code":"explicit"}`, 400)
	submit(v, "{}", 400)
	stale := *v
	submit(v, `{"username":"alice","password":"valid-pass-123"}`, 503)
	first := v.Registration
	plain, err := credentials.Decrypt(db.Directory, "registry-registration.key", "registry.registration/"+v.Hash, first)
	if err != nil || strings.Contains(plain, invitation) {
		t.Fatal("unexpected stored registration", err)
	}
	submit(&stale, `{"username":"bob","password":"valid-pass-456"}`, 503)
	if first == "" || stale.Registration != first {
		t.Fatal("retry replaced original ciphertext")
	}
	submit(v, "{}", 503)
	submit(v, "null", 400)

	id, err := db.CheckMode("registry")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	t.Cleanup(s.Hub.Close)
	startLink(t, server.URL, s.Hub.Token, strings.Repeat("a", 32), id, func(_ context.Context, req Request) (any, error) {
		if req.Action == "register" {
			var data httpapi.Registration
			if json.Unmarshal(req.Body, &data) != nil || data.Username != "alice" || data.InvitationCode != invitation {
				t.Error("lost original registration or invitation")
			}
			return nil, httpapi.NewError(409, "conflict")
		}
		return true, nil
	})
	awaitLink(t, s.Hub)
	submit(v, "{}", 409)
	var stored string
	if err := db.SQL.QueryRow("SELECT registration FROM registry_sessions WHERE token_hash=?", v.Hash).Scan(&stored); err != nil || stored != "" {
		t.Fatal("4xx did not clear registration", err)
	}
	v.Registered = true
	submit(v, "{}", 200)
	submit(v, "[]", 400)
}

func TestRegistrationRateLimitsIndependent(t *testing.T) {
	s := NewServer(nil, "", "", nil, false)
	v := &session{Registered: true}
	request := func(action string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		if action == "validate" {
			s.servePage(w, r, "/", "invitation", nil)
		} else {
			s.serveAction(w, r, v, "invitation", action)
		}
		if w.Code != want {
			t.Fatalf("%s status %d want %d", action, w.Code, want)
		}
	}
	// An offline control answers 503 for admitted validation, options and retry.
	for range 60 {
		request("validate", 503)
	}
	for _, tc := range []struct {
		action            string
		admitted, limited int
	}{
		{"/api/options", 503, 429},
		{"/api/register", 200, 429},
		{"/api/retry", 503, 409},
	} {
		for range 60 {
			request(tc.action, tc.admitted)
		}
		request(tc.action, tc.limited)
	}
}
