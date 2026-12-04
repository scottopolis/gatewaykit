// Package metrics keeps the live state of a running gateway: what each route
// loaded, how each one is behaving right now, and the last few requests.
//
// The gateway records one event per request, in the same place it writes the
// access log, and the admin page reads one snapshot. Nothing here grows
// without bound: there is one counter set per route and per configured target,
// and recent requests live in a fixed-size ring.
//
// Metrics holds no header values, so an API key cannot reach the admin page.
package metrics

import (
	"sync"
	"time"
)

// Recent is how many requests the ring remembers.
const Recent = 50

// maxPath bounds one ring entry: a client can ask for a very long path.
const maxPath = 200

// Gateway error codes that deserve their own counter. These are the "error"
// values in the gateway's JSON error bodies, so they are a stable contract.
const (
	outcomeRateLimited = "rate_limited"
	outcomeBreakerOpen = "service_unavailable"
)

// Metrics collects per-route counters and recent requests. A nil *Metrics is
// not usable; the gateway holds nil to mean "not collecting".
type Metrics struct {
	now     func() time.Time
	started time.Time

	mu       sync.Mutex
	routes   []*routeStats
	byPath   map[string]*routeStats
	unrouted Counts // 400, 404 and /health: requests that matched no route
	ring     [Recent]Request
	next     int // where the next request goes in the ring
	total    int
}

// New starts collecting. now is the clock, for uptime; nil means time.Now.
func New(now func() time.Time) *Metrics {
	if now == nil {
		now = time.Now
	}
	return &Metrics{now: now, started: now(), byPath: map[string]*routeStats{}}
}

type routeStats struct {
	info    RouteInfo
	state   func() RouteState
	counts  Counts
	targets map[string]*Counts // key: upstream host, created from info.Targets
}

// RouteInfo is what the config says about one route. It is filled in once, at
// startup, and holds no secret: the name of the auth header, never its keys.
type RouteInfo struct {
	Path        string   `json:"path"`
	Methods     []string `json:"methods"`
	StripPrefix bool     `json:"strip_prefix"`
	Stages      []string `json:"stages"` // the pipeline actually built for it
	Targets     []string `json:"targets"`
	Balance     string   `json:"balance"`
	Timeout     string   `json:"timeout"`
	RateLimit   string   `json:"rate_limit"`     // "" when the route is unlimited
	Breaker     string   `json:"breaker_config"` // "" when it has no breaker
	Retry       string   `json:"retry"`          // "" when the route does not retry
	AuthHeader  string   `json:"auth_header"`    // "" when the route is public

	// Limits the admin page's demo buttons size themselves from. Zero means
	// the route does not configure that feature.
	RateLimitRequests int `json:"-"`
	BreakerThreshold  int `json:"-"`
	RetryAttempts     int `json:"-"`
}

// RouteState is what a route is doing right now, read when the admin page asks.
type RouteState struct {
	// Breaker is "closed", "open", "half_open", or "" when not configured.
	Breaker         string `json:"breaker"`
	CooldownSeconds int    `json:"cooldown_seconds"`
	InFlight        int    `json:"in_flight"`
	InFlightLimit   int    `json:"in_flight_limit"`
}

// Counts is what happened to the requests on one route, or on one target.
type Counts struct {
	Requests    int   `json:"requests"`
	S2xx        int   `json:"s2xx"`
	S3xx        int   `json:"s3xx"`
	S4xx        int   `json:"s4xx"`
	S5xx        int   `json:"s5xx"`
	RateLimited int   `json:"rate_limited"`
	BreakerOpen int   `json:"breaker_open"`
	Retried     int   `json:"retried"`
	Aborted     int   `json:"aborted"` // the client went away before an answer
	AvgMs       int64 `json:"avg_ms"`
	MaxMs       int64 `json:"max_ms"`

	totalMs int64 // not reported; AvgMs is derived from it
}

// Event is one finished request, as the access log saw it.
type Event struct {
	Time     time.Time
	Method   string
	Path     string
	Route    string // "" when no route matched
	Status   int    // 0 when nothing was written (client gone, aborted stream)
	Outcome  string
	Duration time.Duration
	Upstream string // host of the target that answered, "" when none was reached
	Attempts int
	ClientIP string
}

// Request is one line of the live request log.
type Request struct {
	Time     time.Time `json:"time"`
	Method   string    `json:"method"`
	Path     string    `json:"path"`
	Route    string    `json:"route"`
	Status   int       `json:"status"`
	Outcome  string    `json:"outcome"`
	Ms       int64     `json:"ms"`
	Upstream string    `json:"upstream"`
	Attempts int       `json:"attempts"`
	ClientIP string    `json:"client_ip"`
}

// AddRoute registers one route, in config order. state is called when the
// admin page asks, so the page shows live breaker and in-flight values rather
// than a copy made at startup. Called before the gateway serves anything.
func (m *Metrics) AddRoute(info RouteInfo, state func() RouteState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rs := &routeStats{info: info, state: state, targets: map[string]*Counts{}}
	for _, host := range info.Targets {
		rs.targets[host] = &Counts{}
	}
	m.routes = append(m.routes, rs)
	m.byPath[info.Path] = rs
}

// Record stores one finished request. It is called once per request, from the
// access log, and never blocks on anything but its own mutex.
func (m *Metrics) Record(e Event) {
	if len(e.Path) > maxPath {
		e.Path = e.Path[:maxPath] + "…"
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	counts := &m.unrouted
	if rs := m.byPath[e.Route]; rs != nil {
		counts = &rs.counts
		// Only hosts from the config have a counter, so a surprising value
		// cannot grow the map.
		if t := rs.targets[e.Upstream]; t != nil {
			t.add(e)
		}
	}
	counts.add(e)

	m.ring[m.next] = Request{
		Time: e.Time, Method: e.Method, Path: e.Path, Route: e.Route,
		Status: e.Status, Outcome: e.Outcome, Ms: e.Duration.Milliseconds(),
		Upstream: e.Upstream, Attempts: e.Attempts, ClientIP: e.ClientIP,
	}
	m.next = (m.next + 1) % Recent
	m.total++
}

func (c *Counts) add(e Event) {
	c.Requests++
	switch {
	case e.Status == 0:
		c.Aborted++
	case e.Status < 300:
		c.S2xx++
	case e.Status < 400:
		c.S3xx++
	case e.Status < 500:
		c.S4xx++
	default:
		c.S5xx++
	}
	switch e.Outcome {
	case outcomeRateLimited:
		c.RateLimited++
	case outcomeBreakerOpen:
		c.BreakerOpen++
	}
	if e.Attempts > 1 {
		c.Retried++
	}
	ms := e.Duration.Milliseconds()
	c.totalMs += ms
	if ms > c.MaxMs {
		c.MaxMs = ms
	}
	c.AvgMs = c.totalMs / int64(c.Requests)
}

// Snapshot is everything the admin page shows, copied so the page's encoder
// never touches live state.
type Snapshot struct {
	StartedAt     time.Time `json:"started_at"`
	UptimeSeconds int       `json:"uptime_seconds"`
	Total         int       `json:"total_requests"`
	Routes        []Route   `json:"routes"`
	Unrouted      Counts    `json:"unrouted"`
	Recent        []Request `json:"recent"` // newest first
}

// Route is one route's config, live state, and counters.
type Route struct {
	RouteInfo
	State   RouteState `json:"state"`
	Counts  Counts     `json:"counts"`
	Targets []Target   `json:"target_counts"`
}

// Target is one upstream target's share of a route's traffic.
type Target struct {
	Host string `json:"host"`
	Counts
}

// Snapshot copies the counters under the lock, then asks each route for its
// live state. The state probes run outside the lock, so a route's own mutex is
// never taken while this one is held.
func (m *Metrics) Snapshot() Snapshot {
	m.mu.Lock()
	s := Snapshot{
		StartedAt: m.started,
		Total:     m.total,
		Unrouted:  m.unrouted,
		Routes:    make([]Route, 0, len(m.routes)),
		Recent:    make([]Request, 0, min(m.total, Recent)),
	}
	probes := make([]func() RouteState, 0, len(m.routes))
	for _, rs := range m.routes {
		r := Route{RouteInfo: rs.info, Counts: rs.counts}
		for _, host := range rs.info.Targets {
			r.Targets = append(r.Targets, Target{Host: host, Counts: *rs.targets[host]})
		}
		s.Routes = append(s.Routes, r)
		probes = append(probes, rs.state)
	}
	for i := range cap(s.Recent) {
		s.Recent = append(s.Recent, m.ring[((m.next-1-i)%Recent+Recent)%Recent])
	}
	m.mu.Unlock()

	for i, probe := range probes {
		if probe != nil {
			s.Routes[i].State = probe()
		}
	}
	s.UptimeSeconds = int(m.now().Sub(s.StartedAt).Seconds())
	return s
}
