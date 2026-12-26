package containers

import (
	"strings"
	"testing"

	"project-alpha/internal/httpapi"
)

func TestInvalidOwnerRequests(t *testing.T) {
	h, _, _ := fixture(t)
	id := strings.Repeat("a", 64)
	for _, invalid := range []map[string]any{
		{"container_id": id},
		{"container_id": id, "owner": nil},
		{"container_id": id, "owner": "", "snapshot_id": "old"},
		{"container_id": id, "Owner": "bob"},
	} {
		if status, body := call(h, "PUT", httpapi.OwnersPath, httpapi.JSONText(invalid), admin); status != 400 {
			t.Fatal(status, body)
		}
	}
}
