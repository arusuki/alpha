package storage

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDirectoryUpdatesResumeFromLastEventID(t *testing.T) {
	p := newTestPlatform(t)
	p.Login(true, "administrator", "A-test-password-123")
	p.configure()
	id := p.Expect(202, "POST", "/api/jobs", nil, nil)["id"].(string)
	waitChangesWorker(t, p, id)
	for revision := range 2 {
		job := p.Expect(202, "POST", "/api/jobs/"+id+"/expand", object{"revision": revision, "path": p.storage}, nil)
		waitChangesWorker(t, p, job["id"].(string))
	}
	server := httptest.NewServer(p.s)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/jobs/"+id+"/events?revision=0", nil)
	req.Header.Set("Cookie", p.Cookie)
	req.Header.Set("Last-Event-ID", "1")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatal("SSE unavailable", response.Status)
	}
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "data: ") {
			var patch object
			if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &patch); err != nil {
				t.Fatal(err)
			}
			if numberInt64(patch["base_revision"]) != 1 || numberInt64(patch["revision"]) != 2 {
				t.Fatal("SSE resume lost its cursor", patch)
			}
			cancel()
			return
		}
	}
	t.Fatal("no SSE changes", scanner.Err())
}
