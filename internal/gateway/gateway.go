// Package gateway turns a validated config into an http.Handler.
//
// For every request: /health is answered directly; otherwise the path is
// checked, the longest matching route is found (404 if none), the method is
// checked (405), and the request enters that route's pipeline. Each route's
// pipeline is built once, at startup, from only the features it configures.
package gateway

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/scottopolis/gatewaykit/internal/auth"
	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/metrics"
	"github.com/scottopolis/gatewaykit/internal/proxy"
	"github.com/scottopolis/gatewaykit/internal/ratelimit"
	"github.com/scottopolis/gatewaykit/internal/respond"
	"github.com/scottopolis/gatewaykit/internal/transform"
)

// Options holds dependencies that tests replace. Zero values use real ones.
type Options struct {
	Logger *slog.Logger
	Now    func() time.Time // the clock; tests advance it instead of sleeping
	// Metrics collects what the admin page shows. Nil means the gateway
	// records nothing beyond the access log.
	Metrics *metrics.Metrics
}

// Gateway is the root handler.
type Gateway struct {
	routes  []*route // sorted longest path first
	started time.Time
	now     func() time.Time
	log     *slog.Logger
	metrics *metrics.Metrics // nil when not collecting
}

type route struct {
	path    string
	methods map[string]bool
	allow   string // value of the Allow header on 405
	handler http.Handler
	// strip lists other routes' API key headers. A client may send its key
	// to a public route; it must not reach that route's upstream either.
	strip []string
}

// Middleware wraps the next stage of a route's pipeline. A feature such as
// auth or rate limiting is one Middleware built from its config block.
type Middleware func(next http.Handler) http.Handler

// New builds the gateway. cfg must come from config.Parse or config.Load.
func New(cfg *config.Config, opts Options) (*Gateway, error) {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	g := &Gateway{started: opts.Now(), now: opts.Now, log: opts.Logger, metrics: opts.Metrics}
	transport := proxy.NewTransport()

	for _, rc := range cfg.Routes {
		r := &route{path: rc.Path, methods: map[string]bool{}}
		for _, m := range rc.Methods {
			r.methods[m] = true
		}
		r.allow = strings.Join(rc.Methods, ", ")

		// The config package parses the whole schema, so any valid config
		// loads. Features not built yet are reported, never silently ignored,
		// and a missing security feature stops startup (fail closed).
		for _, feature := range notImplemented(rc) {
			if securityFeatures[feature] {
				return nil, fmt.Errorf("route %s: %s is configured but not implemented; refusing to serve it unprotected", rc.Path, feature)
			}
			g.log.Warn("feature configured but not implemented", "route", rc.Path, "feature", feature)
		}

		pr := proxy.New(rc, transport, g.log, g.now)
		h, stages, err := buildPipeline(rc, pr, opts.Now)
		if err != nil {
			return nil, fmt.Errorf("route %s: %w", rc.Path, err)
		}
		r.handler = h
		g.routes = append(g.routes, r)
		if g.metrics != nil {
			// The page reports the stages that were built, not a second list
			// that could drift from them, and reads pr for live state.
			g.metrics.AddRoute(describe(rc, stages), func() metrics.RouteState {
				s := pr.State()
				return metrics.RouteState{
					Breaker:         s.Breaker,
					CooldownSeconds: s.CooldownSeconds,
					InFlight:        s.InFlight,
					InFlightLimit:   s.InFlightLimit,
				}
			})
		}
	}
	warnSharedUpstreams(cfg, g.log)
	for i, rt := range g.routes {
		own := "" // this route's auth header; its auth stage removes it after checking
		if a := cfg.Routes[i].Auth; a != nil {
			own = http.CanonicalHeaderKey(a.Header)
		}
		for _, rc := range cfg.Routes {
			if rc.Auth != nil && http.CanonicalHeaderKey(rc.Auth.Header) != own {
				rt.strip = append(rt.strip, rc.Auth.Header)
			}
		}
	}
	// Longest prefix wins, so /api/users/admin beats /api/users beats /.
	sort.SliceStable(g.routes, func(i, j int) bool { return len(g.routes[i].path) > len(g.routes[j].path) })
	return g, nil
}

// describe summarizes one route for the admin page: what the config says and
// which stages were built for it. It copies no secret: an auth block shows up
// as the "auth" stage, never as its header name or keys.
func describe(rc config.Route, stages []string) metrics.RouteInfo {
	info := metrics.RouteInfo{
		Path:        rc.Path,
		Methods:     rc.Methods,
		StripPrefix: rc.StripPrefix,
		Stages:      stages,
		Balance:     rc.Upstream.Balance,
		Timeout:     rc.Upstream.Timeout.Duration.String(),
	}
	for _, t := range rc.Upstream.Targets {
		info.Targets = append(info.Targets, t.Parsed.Host)
	}
	if a := rc.Auth; a != nil {
		info.AuthHeader = http.CanonicalHeaderKey(a.Header)
	}
	if rl := rc.RateLimit; rl != nil {
		info.RateLimit = fmt.Sprintf("%d per %s (%s, per %s)", rl.Requests, rl.Window.Duration, rl.Strategy, rl.Per)
		info.RateLimitRequests = rl.Requests
	}
	if cb := rc.CircuitBreaker; cb != nil {
		info.Breaker = fmt.Sprintf("%d failures per %s, cooldown %s", cb.Threshold, cb.Window.Duration, cb.Cooldown.Duration)
		info.BreakerThreshold = cb.Threshold
	}
	if rt := rc.Retry; rt != nil {
		info.Retry = fmt.Sprintf("%d attempts, %s backoff from %s", rt.Attempts, rt.Backoff, rt.InitialDelay.Duration)
		info.RetryAttempts = rt.Attempts
	}
	return info
}

// securityFeatures must never be skipped: a route that configures one is
// refused at startup rather than served without it.
var securityFeatures = map[string]bool{"auth": true}

// notImplemented lists the config blocks on rc that the gateway does not act
// on yet. Each entry is removed as its feature lands.
func notImplemented(rc config.Route) []string {
	var out []string
	add := func(configured bool, name string) {
		if configured {
			out = append(out, name)
		}
	}
	add(rc.HealthCheck != nil, "health_check")
	add(rc.RequestTransform != nil && rc.RequestTransform.Body != nil, "request_transform.body")
	add(rc.ResponseTransform != nil && rc.ResponseTransform.Body != nil, "response_transform.body")
	return out
}

// warnSharedUpstreams flags a route without auth that forwards to the same
// upstream host as a route with auth. The gateway can only protect the paths
// it routes; if the backend serves the protected resource under another
// path too (for example via strip_prefix), the public route reaches it.
func warnSharedUpstreams(cfg *config.Config, log *slog.Logger) {
	protected := map[string]string{} // upstream host -> protected route path
	for _, rc := range cfg.Routes {
		if rc.Auth != nil {
			for _, t := range rc.Upstream.Targets {
				protected[t.Parsed.Host] = rc.Path
			}
		}
	}
	for _, rc := range cfg.Routes {
		if rc.Auth != nil {
			continue
		}
		for _, t := range rc.Upstream.Targets {
			if p, ok := protected[t.Parsed.Host]; ok {
				log.Warn("public route shares an upstream with a protected route; make sure the backend does not serve protected resources under the public path",
					"route", rc.Path, "protected_route", p, "upstream", t.Parsed.Host)
			}
		}
	}
}

// buildPipeline wraps the proxy in the stages this route configures. Stages
// listed first run first on the request (and last on the response). It also
// returns their names, in order, for the admin page.
func buildPipeline(rc config.Route, terminal http.Handler, now func() time.Time) (http.Handler, []string, error) {
	var stages []Middleware
	var names []string
	add := func(name string, m Middleware) {
		stages = append(stages, m)
		names = append(names, name)
	}
	// Auth runs first, so unauthenticated requests are rejected before they
	// cost anything, including a real client's rate-limit quota.
	if rc.Auth != nil {
		add("auth", auth.APIKey(*rc.Auth))
	}
	// Each route has its own limiter (and the global default is copied into
	// each route by the config package), so routes never share a quota.
	if rc.RateLimit != nil {
		add("rate_limit", ratelimit.New(*rc.RateLimit, now).Middleware)
	}
	// Transforms run on requests that passed auth and rate limiting. The
	// response transform also covers the gateway's own 502/504 responses.
	if t := rc.RequestTransform; t != nil && t.Headers != nil {
		add("request_transform", transform.RequestHeaders(*t.Headers, rc.Path, now))
	}
	if t := rc.ResponseTransform; t != nil && t.Headers != nil {
		add("response_transform", transform.ResponseHeaders(*t.Headers, rc.Path, now))
	}

	h := terminal
	for i := len(stages) - 1; i >= 0; i-- {
		h = stages[i](h)
	}
	return h, names, nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := g.now()
	id := newRequestID()
	w.Header().Set("X-Request-ID", id)
	r.Header.Set("X-Request-ID", id) // forwarded, so upstream logs can be joined to ours

	rec := &recorder{ResponseWriter: w}
	defer g.logRequest(rec, r, id, start)
	g.serve(rec, r)
}

func (g *Gateway) serve(w *recorder, r *http.Request) {
	defer func() {
		// A bug in one request must not take down the gateway. (net/http
		// would also recover, but it drops the connection with no response.)
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			g.log.Error("panic serving request", "path", r.URL.Path, "panic", v)
			if w.status != 0 {
				// The response has started, so an error body would be appended
				// to it under the wrong status. Drop the connection instead,
				// so the client sees a broken response, not a wrong one.
				panic(http.ErrAbortHandler)
			}
			respond.Error(w, http.StatusInternalServerError, "internal_error", "internal gateway error")
		}
	}()

	if r.URL.Path == "/health" {
		g.health(w, r)
		return
	}
	if !isCanonical(r.URL) {
		respond.Error(w, http.StatusBadRequest, "bad_request", "path must not contain '.', '..', '//', encoded slashes, or double encoding")
		return
	}
	rt := g.match(r.URL.Path)
	if rt == nil {
		respond.Error(w, http.StatusNotFound, "not_found", "no route matches "+r.URL.Path)
		return
	}
	w.route = rt.path
	if !rt.methods[r.Method] {
		w.Header().Set("Allow", rt.allow)
		respond.Error(w, http.StatusMethodNotAllowed, "method_not_allowed", r.Method+" is not allowed on "+rt.path)
		return
	}
	for _, h := range rt.strip {
		r.Header.Del(h)
	}
	rt.handler.ServeHTTP(w, r)
}

func (g *Gateway) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		respond.Error(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET /health")
		return
	}
	respond.JSON(w, http.StatusOK, map[string]any{
		"status":         "healthy",
		"uptime_seconds": int(g.now().Sub(g.started).Seconds()),
	})
}

// match returns the longest route whose path is a prefix of p on a segment
// boundary: /api/users matches /api/users and /api/users/1, not /api/usersx.
func (g *Gateway) match(p string) *route {
	for _, rt := range g.routes {
		if rt.path == "/" || p == rt.path || strings.HasPrefix(p, rt.path+"/") {
			return rt
		}
	}
	return nil
}

// isCanonical rejects paths that could be matched against one route's
// policies here but resolved to a different path by the upstream, such as
// /api/public/../internal or /api/public%2F..%2Finternal.
func isCanonical(u *url.URL) bool {
	p := u.Path
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "//") {
		return false
	}
	// A '%' left after decoding (from %25) means a double-encoded path such
	// as %252e%252e, which an upstream that decodes again would turn into "..".
	if strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") || strings.ContainsAny(p, "\\%") {
		return false
	}
	// path.Clean removes a trailing slash, which is legitimate, so compare
	// without it.
	trimmed := p
	if len(p) > 1 {
		trimmed = strings.TrimSuffix(p, "/")
	}
	return path.Clean(trimmed) == trimmed
}
