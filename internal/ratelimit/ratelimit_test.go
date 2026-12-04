package ratelimit

import (
	"fmt"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
)

func TestRateLimit_PerIPBucketsAreSeparateAndForgottenWhenIdle(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cfg := config.RateLimit{Requests: 1, Window: config.Duration{Duration: 10 * time.Second}, Strategy: "sliding_window", Per: "ip"}
	l := New(cfg, func() time.Time { return now })

	for i := 0; i < 1000; i++ {
		if ok, _ := l.Allow(fmt.Sprintf("10.0.%d.%d", i/256, i%256)); !ok {
			t.Fatalf("client %d should have its own quota", i)
		}
	}
	if ok, _ := l.Allow("10.0.0.0"); ok {
		t.Error("a client's second request should be limited")
	}
	if len(l.buckets) != 1000 {
		t.Fatalf("buckets = %d", len(l.buckets))
	}
	// One window later, idle clients are swept so memory stays bounded.
	now = now.Add(10 * time.Second)
	l.Allow("new-client")
	if len(l.buckets) != 1 {
		t.Errorf("after a window, %d buckets remain; want only the new client", len(l.buckets))
	}
}
