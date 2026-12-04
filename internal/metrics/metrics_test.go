package metrics

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// clock is a time source the test moves by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestMetrics_CountsRequestsPerRouteAndTarget(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &clock{t: start}
	m := New(c.now)
	m.AddRoute(RouteInfo{Path: "/api/orders", Targets: []string{"a:1", "b:2"}}, func() RouteState {
		return RouteState{Breaker: "open", CooldownSeconds: 7}
	})
	m.AddRoute(RouteInfo{Path: "/api/users"}, nil)

	// Six requests on /api/orders: two fast 200s from a:1, one 404, one 429,
	// one 503 from the breaker, and one retried 500 from b:2. Plus a 404 that
	// matched no route at all.
	events := []Event{
		{Route: "/api/orders", Status: 200, Outcome: "proxied", Upstream: "a:1", Attempts: 1, Duration: 10 * time.Millisecond},
		{Route: "/api/orders", Status: 200, Outcome: "proxied", Upstream: "a:1", Attempts: 1, Duration: 30 * time.Millisecond},
		{Route: "/api/orders", Status: 404, Outcome: "proxied", Upstream: "a:1", Attempts: 1, Duration: 20 * time.Millisecond},
		{Route: "/api/orders", Status: 429, Outcome: "rate_limited", Duration: 0},
		{Route: "/api/orders", Status: 503, Outcome: "service_unavailable", Duration: 0},
		{Route: "/api/orders", Status: 500, Outcome: "proxied", Upstream: "b:2", Attempts: 3, Duration: 60 * time.Millisecond},
		{Route: "", Status: 404, Outcome: "not_found", Duration: 0},
	}
	for _, e := range events {
		e.Time = start
		m.Record(e)
	}

	c.t = start.Add(90 * time.Second) // uptime is measured from New
	s := m.Snapshot()
	if s.Total != 7 || s.UptimeSeconds != 90 {
		t.Errorf("total = %d, uptime = %d; want 7 and 90", s.Total, s.UptimeSeconds)
	}
	orders := s.Routes[0]
	// Worked out by hand: 6 requests, 2 of them 2xx, 429 and 503 counted both
	// by status class and by outcome, average over (10+30+20+0+0+60)/6 = 20ms.
	want := Counts{
		Requests: 6, S2xx: 2, S4xx: 2, S5xx: 2,
		RateLimited: 1, BreakerOpen: 1, Retried: 1,
		AvgMs: 20, MaxMs: 60,
	}
	got := orders.Counts
	got.totalMs = 0
	if got != want {
		t.Errorf("orders counts =\n%+v\nwant\n%+v", got, want)
	}
	if orders.State.Breaker != "open" || orders.State.CooldownSeconds != 7 {
		t.Errorf("live state = %+v, want the probe's values", orders.State)
	}
	if len(orders.Targets) != 2 || orders.Targets[0].Requests != 3 || orders.Targets[1].Requests != 1 {
		t.Errorf("per-target counts = %+v", orders.Targets)
	}
	if s.Routes[1].Counts.Requests != 0 {
		t.Errorf("a route with no traffic should stay at zero, got %+v", s.Routes[1].Counts)
	}
	if s.Unrouted.Requests != 1 || s.Unrouted.S4xx != 1 {
		t.Errorf("unrouted = %+v, want the one 404 that matched no route", s.Unrouted)
	}
}

// An unknown route or upstream must not create a counter: both come from
// requests, so a map keyed by them would grow without bound.
func TestMetrics_UnknownRouteAndUpstreamDoNotAllocate(t *testing.T) {
	m := New(nil)
	m.AddRoute(RouteInfo{Path: "/a", Targets: []string{"known:1"}}, nil)
	m.Record(Event{Route: "/nope", Status: 200, Duration: time.Millisecond})
	m.Record(Event{Route: "/a", Status: 200, Upstream: "surprise:9", Duration: time.Millisecond})

	if len(m.byPath) != 1 || len(m.routes[0].targets) != 1 {
		t.Fatalf("maps grew: %d routes, %d targets", len(m.byPath), len(m.routes[0].targets))
	}
	s := m.Snapshot()
	if s.Unrouted.Requests != 1 {
		t.Errorf("unknown route should count as unrouted, got %+v", s.Unrouted)
	}
	// The route still counts the request; only the per-target split cannot.
	if s.Routes[0].Counts.Requests != 1 || s.Routes[0].Targets[0].Requests != 0 {
		t.Errorf("route = %+v, targets = %+v", s.Routes[0].Counts, s.Routes[0].Targets)
	}
}

func TestMetrics_RingKeepsTheNewestRequestsNewestFirst(t *testing.T) {
	m := New(nil)
	m.AddRoute(RouteInfo{Path: "/a"}, nil)
	// One more than the ring holds, so the oldest must fall out.
	for i := range Recent + 10 {
		m.Record(Event{Route: "/a", Path: "/a/" + string(rune('A'+i%26)), Status: 200 + i, Duration: time.Millisecond})
	}
	s := m.Snapshot()
	if len(s.Recent) != Recent {
		t.Fatalf("ring holds %d requests, want %d", len(s.Recent), Recent)
	}
	// The last request recorded is first, and the oldest kept is the 50th
	// from the end: statuses 259 down to 210.
	if s.Recent[0].Status != 200+Recent+9 || s.Recent[Recent-1].Status != 200+10 {
		t.Errorf("ring = %d .. %d, want %d .. %d",
			s.Recent[0].Status, s.Recent[Recent-1].Status, 200+Recent+9, 210)
	}
	if s.Total != Recent+10 {
		t.Errorf("total = %d, want every request counted", s.Total)
	}
}

// Before the ring has filled, Snapshot must report only real requests, not
// zero-valued slots.
func TestMetrics_PartialRingReportsOnlyRealRequests(t *testing.T) {
	m := New(nil)
	m.AddRoute(RouteInfo{Path: "/a"}, nil)
	m.Record(Event{Route: "/a", Path: "/a/1", Status: 200})
	m.Record(Event{Route: "/a", Path: "/a/2", Status: 201})
	s := m.Snapshot()
	if len(s.Recent) != 2 || s.Recent[0].Path != "/a/2" || s.Recent[1].Path != "/a/1" {
		t.Errorf("recent = %+v, want the two requests newest first", s.Recent)
	}
}

// A client chooses the path, so one request must not be able to store an
// unbounded string.
func TestMetrics_LongPathIsTruncated(t *testing.T) {
	m := New(nil)
	m.Record(Event{Path: "/" + strings.Repeat("x", 5000), Status: 404})
	if got := len([]rune(m.Snapshot().Recent[0].Path)); got != maxPath+1 {
		t.Errorf("stored path is %d runes, want %d plus the ellipsis", got, maxPath)
	}
}

// Record runs on every request and Snapshot on every page poll, so they must
// be safe together. Run with -race.
func TestMetrics_ConcurrentRecordAndSnapshot(t *testing.T) {
	m := New(nil)
	m.AddRoute(RouteInfo{Path: "/a", Targets: []string{"t:1"}}, func() RouteState {
		return RouteState{Breaker: "closed", InFlight: 1}
	})
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(2)
		go func() { defer wg.Done(); m.Record(Event{Route: "/a", Status: 200, Upstream: "t:1"}) }()
		go func() { defer wg.Done(); m.Snapshot() }()
	}
	wg.Wait()
	if got := m.Snapshot().Routes[0].Counts.Requests; got != 50 {
		t.Errorf("counted %d of 50 concurrent requests", got)
	}
}
