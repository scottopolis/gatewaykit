package proxy

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/respond"
)

type breakerState int

const (
	closed breakerState = iota
	open
	halfOpen
)

type breaker struct {
	mu       sync.Mutex
	config   config.CircuitBreaker
	now      func() time.Time
	state    breakerState
	epoch    uint64 // ignore old in-flight attempts after opening
	failures []time.Time
	until    time.Time
}

// admit returns the epoch of the attempt, or writes a 503 if it cannot start.
func (b *breaker) admit(w http.ResponseWriter) (uint64, bool) {
	if b == nil {
		return 0, true
	}
	b.mu.Lock()
	now := b.now()
	if b.state == closed || (b.state == open && !now.Before(b.until)) {
		if b.state == open {
			b.state = halfOpen
		}
		epoch := b.epoch
		b.mu.Unlock()
		return epoch, true
	}
	seconds := secondsLeft(b.until.Sub(now))
	b.mu.Unlock()
	respond.Outcome(w, "service_unavailable") // for the access log and the admin page
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(503)
	fmt.Fprintf(w, `{"error": "service_unavailable", "retry_after": %d}`, seconds)
	return 0, false
}

// report describes the breaker for the admin page. A cooldown that has run out
// reads as half-open: the breaker is still marked open, but the next request
// will be let through as the trial.
func (b *breaker) report() (string, int) {
	if b == nil {
		return "", 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.state == closed:
		return "closed", 0
	case b.state == open && b.now().Before(b.until):
		return "open", secondsLeft(b.until.Sub(b.now()))
	}
	return "half_open", 0
}

// secondsLeft rounds a remaining duration up, so Retry-After never says 0.
func secondsLeft(remaining time.Duration) int {
	if remaining <= 0 {
		return 0
	}
	seconds := int(remaining / time.Second)
	if remaining%time.Second != 0 {
		seconds++
	}
	return seconds
}

// An abandoned trial (client cancellation or bad input) has no upstream
// verdict. Give the next request its place without restarting the cooldown.
func (b *breaker) abandon(epoch uint64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if epoch == b.epoch && b.state == halfOpen {
		b.state = open
	}
}

// finish reports whether the breaker is open, so a retry can skip its backoff
// and return the cooldown response immediately.
func (b *breaker) finish(epoch uint64, failed bool) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if epoch != b.epoch {
		return b.state != closed
	}
	if !failed {
		if b.state == halfOpen {
			b.state = closed
		}
		return false
	}
	now := b.now()
	if b.state == closed {
		cutoff := now.Add(-b.config.Window.Duration)
		for len(b.failures) > 0 && !b.failures[0].After(cutoff) {
			b.failures = b.failures[1:]
		}
		b.failures = append(b.failures, now)
		if len(b.failures) < b.config.Threshold {
			return false
		}
	}
	b.state = open
	b.epoch++
	b.until = now.Add(b.config.Cooldown.Duration)
	b.failures = nil
	return true
}
