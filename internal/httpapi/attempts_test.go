package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAttemptLimitFixedWindowAndCapacity(t *testing.T) {
	l := NewAttemptLimit(2, 1)
	now := time.Now()
	if !l.allow("alice", now) || l.allow("bob", now) || !l.allow("alice", now.Add(time.Minute)) || l.allow("alice", now.Add(4*time.Minute)) {
		t.Fatal("wrong per-client limit or capacity")
	}
	if !l.allow("bob", now.Add(5*time.Minute)) {
		t.Fatal("expired address still occupies a slot")
	}
}

func TestSlidingAttemptLimit(t *testing.T) {
	l := NewSlidingAttemptLimit(2, 1)
	now := time.Now()
	if !l.allow("a", now) || !l.allow("a", now.Add(time.Minute)) || l.allow("a", now.Add(5*time.Minute)) {
		t.Fatal("window must start at the latest admitted request")
	}
	boundary := now.Add(6 * time.Minute)
	if l.allow("b", boundary) || l.allow("a", boundary) || !l.allow("b", boundary.Add(time.Nanosecond)) {
		t.Fatal("denial extended the window or capacity expired too soon")
	}
}

func TestAttemptLimitResetOnlyCallerIP(t *testing.T) {
	l := NewSlidingAttemptLimit(1, 2)
	a := httptest.NewRequest("GET", "/", nil)
	b := httptest.NewRequest("GET", "/", nil)
	a.RemoteAddr, b.RemoteAddr = "192.0.2.1:1000", "192.0.2.2:2000"
	if !l.Allow(a) || !l.Allow(b) || l.Allow(a) {
		t.Fatal("unexpected attempt count")
	}
	a.RemoteAddr = "192.0.2.1:1001"
	l.Reset(a)
	if !l.Allow(a) || l.Allow(b) {
		t.Fatal("reset must ignore ports and preserve other clients")
	}
}

func TestTrustedProxySingleHop(t *testing.T) {
	var proxies TrustedProxies
	for _, invalid := range []string{"", "localhost", "192.0.2.10:80", "192.0.2.0/33", "fe80::1%en0"} {
		if proxies.Set(invalid) == nil {
			t.Fatalf("accepted invalid trusted peer %q", invalid)
		}
	}
	for _, peer := range []string{"192.0.2.0/24", "2001:db8::1"} {
		if err := proxies.Set(peer); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		peer   string
		header []string
		want   string
	}{
		{"192.0.2.3:42", []string{"198.51.100.5"}, "198.51.100.5"},
		{"[2001:db8::1]:42", []string{"2001:db8:0:0::3"}, "2001:db8::3"},
		{"[::ffff:192.0.2.5]:42", []string{"::ffff:198.51.100.1"}, "198.51.100.1"},
		{"127.0.0.1:42", []string{"198.51.100.5"}, "127.0.0.1"},
		{"[2001:db8::2]:42", []string{"198.51.100.5"}, "2001:db8::2"},
		{"192.0.2.3:42", nil, "192.0.2.3"},
		{"192.0.2.3:42", []string{"bad"}, "192.0.2.3"},
		{"192.0.2.3:42", []string{"fe80::2%en1"}, "192.0.2.3"},
		{"192.0.2.3:42", []string{"198.51.100.1, 198.51.100.2"}, "192.0.2.3"},
		{"192.0.2.3:42", []string{"198.51.100.1", "198.51.100.2"}, "192.0.2.3"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		r.Header["X-Forwarded-For"] = tc.header
		r.Header.Set("X-Real-IP", "203.0.113.1")
		proxies.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if ip := ClientIP(r); ip != tc.want || r.RemoteAddr != tc.peer {
				t.Errorf("peer %q, forwarded %q: got %q, want %q", tc.peer, tc.header, ip, tc.want)
			}
		})).ServeHTTP(httptest.NewRecorder(), r)
		if ClientIP(r) == "198.51.100.5" {
			t.Fatal("trusted forwarded address without configured proxy")
		}
	}
}
