// Package ratelimit limits how many requests a client (or everyone together)
// may make to one route within a time window.
//
// Both strategies keep their state behind one mutex per route, so concurrent
// requests are counted exactly: with a limit of 10, 50 simultaneous requests
// let exactly 10 through.
package ratelimit

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/proxy"
	"github.com/scottopolis/gatewaykit/internal/respond"
)

// Limiter holds the counters for one route.
type Limiter struct {
	limit   int
	window  time.Duration
	sliding bool
	perIP   bool
	now     func() time.Time

	mu        sync.Mutex
	buckets   map[string]*bucket // key: client IP, or "" for per: global
	lastSweep time.Time
}

// bucket is one client's state.
//   - fixed_window: count requests since windowStart; reset when the window ends.
//   - sliding_window: remember when each allowed request happened, and count
//     those within the last `window`. Exact, and bounded: at most `limit`
//     timestamps are ever kept, because rejected requests are not recorded.
type bucket struct {
	windowStart time.Time
	count       int
	times       []time.Time
	lastSeen    time.Time
}

func New(cfg config.RateLimit, now func() time.Time) *Limiter {
	return &Limiter{
		limit:   cfg.Requests,
		window:  cfg.Window.Duration,
		sliding: cfg.Strategy == "sliding_window",
		perIP:   cfg.Per == "ip",
		now:     now,
		buckets: map[string]*bucket{},
	}
}

// Allow records a request for key and reports whether it is within the limit.
// If not, retryAfter is how long until a request would be allowed.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)

	b := l.buckets[key]
	if b == nil {
		b = &bucket{windowStart: now}
		l.buckets[key] = b
	}
	b.lastSeen = now

	if l.sliding {
		// Drop timestamps that have slid out of the window.
		cutoff := now.Add(-l.window)
		kept := b.times[:0]
		for _, t := range b.times {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		b.times = kept
		if len(b.times) >= l.limit {
			// Allowed again once the oldest request leaves the window.
			return false, b.times[0].Add(l.window).Sub(now)
		}
		b.times = append(b.times, now)
		return true, 0
	}

	if now.Sub(b.windowStart) >= l.window {
		b.windowStart, b.count = now, 0
	}
	if b.count >= l.limit {
		return false, b.windowStart.Add(l.window).Sub(now)
	}
	b.count++
	return true, 0
}

// sweep forgets clients idle for a whole window, at most once per window, so
// memory stays bounded when many different IPs pass through. A client idle
// that long has no requests left in any window, so forgetting it is exact.
func (l *Limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < l.window {
		return
	}
	l.lastSweep = now
	for key, b := range l.buckets {
		if now.Sub(b.lastSeen) >= l.window {
			delete(l.buckets, key)
		}
	}
}

// Middleware rejects requests over the limit with 429 and Retry-After.
func (l *Limiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if l.perIP {
			key = proxy.ClientIP(r)
		}
		ok, retryAfter := l.Allow(key)
		if !ok {
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			respond.Error(w, http.StatusTooManyRequests, "rate_limited",
				"rate limit of "+strconv.Itoa(l.limit)+" requests per "+l.window.String()+" exceeded")
			return
		}
		next.ServeHTTP(w, r)
	})
}
