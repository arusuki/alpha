package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"
)

type TrustedProxies []netip.Prefix

func (p *TrustedProxies) Set(value string) error {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		addr, err := netip.ParseAddr(value)
		if err != nil || addr.Zone() != "" {
			return fmt.Errorf("expected proxy IP or CIDR")
		}
		addr = addr.Unmap()
		prefix = netip.PrefixFrom(addr, addr.BitLen())
	}
	if prefix.Addr().Is4In6() {
		return fmt.Errorf("use an IPv4 CIDR for mapped IPv4 addresses")
	}
	*p = append(*p, prefix.Masked())
	return nil
}

type forwardedClient struct{}

func (p TrustedProxies) Wrap(next http.Handler) http.Handler {
	if len(p) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values("X-Forwarded-For")
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err == nil && len(values) == 1 && slices.ContainsFunc(p, func(prefix netip.Prefix) bool {
			return prefix.Contains(peer.Addr().Unmap())
		}) {
			if ip, err := netip.ParseAddr(values[0]); err == nil && ip.Zone() == "" {
				r = r.WithContext(context.WithValue(r.Context(), forwardedClient{}, ip.Unmap().String()))
			}
		}
		next.ServeHTTP(w, r)
	})
}

type attempt struct {
	count int
	since time.Time
}

type AttemptLimit struct {
	mu                      sync.Mutex
	clients                 map[string]attempt
	maxAttempts, maxClients int
	sliding                 bool
}

func NewAttemptLimit(attempts, clients int) *AttemptLimit {
	return &AttemptLimit{clients: map[string]attempt{}, maxAttempts: attempts, maxClients: clients}
}

func NewSlidingAttemptLimit(attempts, clients int) *AttemptLimit {
	l := NewAttemptLimit(attempts, clients)
	l.sliding = true
	return l
}

func (l *AttemptLimit) Reset(r *http.Request) {
	l.reset(ClientIP(r))
}

func (l *AttemptLimit) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clients, key)
}

func ClientIP(r *http.Request) string {
	if ip, ok := r.Context().Value(forwardedClient{}).(string); ok {
		return ip
	}
	if addr, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return addr.Addr().Unmap().String()
	}
	return r.RemoteAddr
}

func (l *AttemptLimit) AllowAccount(r *http.Request, username string) bool {
	return l.allow(ClientIP(r)+"\x00"+username, time.Now())
}

func (l *AttemptLimit) ResetAccount(r *http.Request, username string) {
	l.reset(ClientIP(r) + "\x00" + username)
}

func (l *AttemptLimit) Allow(r *http.Request) bool {
	return l.allow(ClientIP(r), time.Now())
}

func (l *AttemptLimit) allow(client string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, a := range l.clients {
		age := now.Sub(a.since)
		if age > 5*time.Minute || !l.sliding && age == 5*time.Minute {
			delete(l.clients, key)
		}
	}
	a, exists := l.clients[client]
	if a.count >= l.maxAttempts || !exists && len(l.clients) >= l.maxClients {
		return false
	}
	if !exists || l.sliding {
		a.since = now
	}
	a.count++
	l.clients[client] = a
	return true
}
