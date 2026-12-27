package httpapi

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestJSONObjectChecks(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"valid", " \n{\"username\":\"alice\"}\t", 0},
		{"empty", "", 413},
		{"oversize", "{" + strings.Repeat(" ", 65535) + "}", 413},
		{"media", "{}", 415},
		{"whitespace", " \t", 400},
		{"utf8", "{\"username\":\"\xff\"}", 400},
		{"null", "null", 400},
		{"array", "[]", 400},
		{"broken", "{", 400},
		{"multiple", "{} {}", 400},
		{"trailing", "{} x", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, typed := range []bool{false, true} {
				w := httptest.NewRecorder()
				r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
				if tc.name != "media" {
					r.Header.Set("Content-Type", "application/json; charset=utf-8")
				}
				var err error
				var username string
				if typed {
					var req Registration
					err = DecodeBody(w, r, &req)
					username = req.Username
				} else {
					fields, e := RequestBody(w, r)
					err = e
					username = FieldString(fields, "username")
				}
				var api *Error
				if tc.status == 0 {
					if err != nil || username != "alice" {
						t.Fatalf("typed=%t: %q %v", typed, username, err)
					}
				} else if !errors.As(err, &api) || api.Status != tc.status {
					t.Fatalf("typed=%t: want %d, got %v", typed, tc.status, err)
				}
			}
		})
	}
}

func TestDecodeBodyLimit(t *testing.T) {
	for _, tc := range []struct {
		body   string
		limit  int64
		status int
	}{
		{"{}", 1, 413},
		{"{}", 2, 0},
		{`{"extra":1}`, 100, 400},
		{`{"containers":[{"extra":true}]}`, 100, 400},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		err := DecodeBodyLimit(httptest.NewRecorder(), r, &Registration{}, tc.limit)
		if tc.status == 0 && err == nil {
			continue
		}
		var api *Error
		if !errors.As(err, &api) || api.Status != tc.status {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
