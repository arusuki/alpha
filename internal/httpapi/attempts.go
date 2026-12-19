package httpapi

import (
	"net"
	"net/http"
	"sync"
	"time"
)

type attempt struct {
	count int
	since time.Time
}

type AttemptLimit struct {
	mu                      sync.Mutex
	clients                 map[string]attempt
	maxAttempts, maxClients int
}

func NewAttemptLimit(attempts, clients int) *AttemptLimit {
	return &AttemptLimit{clients: map[string]attempt{}, maxAttempts: attempts, maxClients: clients}
}

func ClientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	return ip
}

func (l *AttemptLimit) Allow(r *http.Request) bool {
	return l.allow(ClientIP(r), time.Now())
}

func (l *AttemptLimit) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, a := range l.clients {
		if now.Sub(a.since) >= 5*time.Minute {
			delete(l.clients, key)
		}
	}
	a, exists := l.clients[ip]
	if a.count >= l.maxAttempts || !exists && len(l.clients) >= l.maxClients {
		return false
	}
	if !exists {
		a.since = now
	}
	a.count++
	l.clients[ip] = a
	return true
}
