package httpapi

import (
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
