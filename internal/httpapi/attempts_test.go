package httpapi

import (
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
