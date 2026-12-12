// Package ratelimit provides a small in-memory sliding-window rate limiter
// keyed by string (typically a client IP) plus a client-IP extraction helper.
//
// It is single-node and process-local: state is lost on restart, which is
// fine for its purpose here (slowing hostile per-IP spam on unauthenticated
// endpoints), not for strict accounting.
package ratelimit

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Limiter allows at most Limit hits per Window per key.
type Limiter struct {
	limit  int
	window time.Duration

	mu   sync.Mutex
	hits map[string][]time.Time
}

func New(limit int, window time.Duration) *Limiter {
	return &Limiter{
		limit:  limit,
		window: window,
		hits:   make(map[string][]time.Time),
	}
}

// Allow reports whether the given key may act now, recording the attempt.
func (l *Limiter) Allow(key string) bool {
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	// Prune expired entries for this key (and a little global housekeeping).
	hits := l.hits[key]
	i := 0
	for i < len(hits) && hits[i].Before(cutoff) {
		i++
	}
	hits = hits[i:]
	if len(hits) >= l.limit {
		l.hits[key] = hits
		return false
	}
	l.hits[key] = append(hits, now)

	// Occasionally drop keys that went fully quiet so the map can't grow
	// without bound after an IP churn (e.g. NAT).
	if len(l.hits) > 10000 {
		for k, hs := range l.hits {
			j := 0
			for j < len(hs) && hs[j].Before(cutoff) {
				j++
			}
			if j == len(hs) {
				delete(l.hits, k)
			}
		}
	}
	return true
}

// RetryAfter returns how long the key should wait, or 0 if allowed.
func (l *Limiter) RetryAfter(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	hits := l.hits[key]
	cutoff := time.Now().Add(-l.window)
	i := 0
	for i < len(hits) && hits[i].Before(cutoff) {
		i++
	}
	if i < len(hits) && len(hits)-i >= l.limit {
		return time.Until(hits[i].Add(l.window))
	}
	return 0
}

// ClientIP extracts the best-effort client address for rate-limit keys.
// Trusts X-Forwarded-For only for the first hop (we sit behind our own
// reverse proxy when there is one); falls back to RemoteAddr.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip := strings.TrimSpace(strings.Split(xff, ",")[0]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

