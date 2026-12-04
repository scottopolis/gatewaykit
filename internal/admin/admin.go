// Package admin serves a live view of the running gateway: every route the
// active config loaded, what each one is doing right now (circuit breaker
// state, in-flight requests), per-route and per-target counters, and the last
// few requests.
//
// It listens on its own address, given with the gateway's -admin flag, so it
// can never collide with a route in the operator's config and can be bound to
// an interface the public cannot reach. It is off unless that flag is given.
//
// Nothing here can read a secret: it shows a snapshot from internal/metrics,
// which stores no header values.
package admin

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scottopolis/gatewaykit/internal/metrics"
	"github.com/scottopolis/gatewaykit/internal/respond"
)

//go:embed index.html
var indexHTML []byte

// Options configures the admin handler.
type Options struct {
	// Metrics is the live state of the gateway. Required.
	Metrics *metrics.Metrics
	// ConfigPath is shown on the page, so it is obvious which config is live.
	ConfigPath string
	// GatewayURL is where the gateway itself listens, for the page's demo
	// buttons. Empty disables them.
	GatewayURL string
}

// maxDemoRequests bounds one click of a demo button: enough to cross a rate
// limit or trip a breaker, not enough to be a load generator.
const maxDemoRequests = 50

// Demo is one button on the page: a small burst of real requests that makes
// one feature visible. They are built from the active config, so a config
// without a rate limit offers no rate-limit button.
type Demo struct {
	Label  string `json:"label"`
	Path   string `json:"path"`
	Method string `json:"method"`
	Count  int    `json:"count"`
	// Auth is the header name a key must be sent in, "" for a public route.
	Auth string `json:"auth_header"`
}

// demos builds the buttons for a config. The failure paths (/status/503,
// /flaky) are served by cmd/mockupstream; against other upstreams the button
// still sends real traffic, it just may not fail.
func demos(routes []metrics.Route) []Demo {
	var out []Demo
	add := func(label, path string, count int, r metrics.Route) {
		method := "GET"
		if len(r.Methods) > 0 && !slices.Contains(r.Methods, method) {
			method = r.Methods[0]
		}
		out = append(out, Demo{Label: label, Path: path, Method: method, Count: count, Auth: r.AuthHeader})
	}
	for _, r := range routes {
		if r.RateLimitRequests > 0 && len(out) == 0 {
			n := min(r.RateLimitRequests+5, maxDemoRequests)
			add(fmt.Sprintf("Send %d to %s (expect 429)", n, r.Path), r.Path, n, r)
		}
	}
	for _, r := range routes {
		if r.BreakerThreshold > 0 {
			n := min(r.BreakerThreshold+2, maxDemoRequests)
			add(fmt.Sprintf("Fail %s %d times (trip breaker)", r.Path, n), r.Path+"/status/503", n, r)
			break
		}
	}
	for _, r := range routes {
		if r.RetryAttempts > 1 {
			add("Hit a flaky upstream on "+r.Path+" (retry)", r.Path+"/flaky", 1, r)
			break
		}
	}
	for _, r := range routes {
		if len(r.Targets) > 1 {
			add(fmt.Sprintf("Send 8 to %s (load balance)", r.Path), r.Path+"/x", 8, r)
			break
		}
	}
	return out
}

// Handler returns the admin page and its JSON API:
//
//	GET  /            the page
//	GET  /api/status  one snapshot of config, live state, counters, requests
//	POST /api/send    send demo requests to one configured route
func Handler(opts Options) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		snap := opts.Metrics.Snapshot()
		var buttons []Demo
		if opts.GatewayURL != "" {
			buttons = demos(snap.Routes)
		}
		respond.JSON(w, http.StatusOK, status{
			ConfigPath: opts.ConfigPath,
			GatewayURL: opts.GatewayURL,
			Demos:      buttons,
			Snapshot:   snap,
		})
	})
	mux.HandleFunc("POST /api/send", func(w http.ResponseWriter, r *http.Request) {
		if opts.GatewayURL == "" {
			respond.Error(w, http.StatusNotFound, "not_found", "demo requests are disabled")
			return
		}
		var req sendRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
			respond.Error(w, http.StatusBadRequest, "bad_request", "body must be JSON")
			return
		}
		statuses, err := send(r.Context(), opts.GatewayURL, opts.Metrics.Snapshot().Routes, req)
		if err != nil {
			respond.Error(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		respond.JSON(w, http.StatusOK, map[string]any{"statuses": statuses})
	})
	// Anything else, including a stray path under /api, is a 404 in the
	// gateway's own error format.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		respond.Error(w, http.StatusNotFound, "not_found", "no admin endpoint at "+r.URL.Path)
	})
	return mux
}

type status struct {
	ConfigPath string `json:"config_path"`
	GatewayURL string `json:"gateway_url"`
	Demos      []Demo `json:"demos"` // empty when demo traffic is disabled
	metrics.Snapshot
}

type sendRequest struct {
	Path   string `json:"path"`   // must be on a configured route
	Method string `json:"method"` // must be one of that route's methods
	Count  int    `json:"count"`
	Key    string `json:"key"` // sent in the route's auth header, if it has one
}

// send drives demo traffic through the gateway so a reviewer can watch rate
// limits, retries, and the circuit breaker happen on the page.
//
// It is deliberately narrow: only a path that a configured route already
// serves, only a method that route allows, at most maxDemoRequests requests,
// one at a time. So the admin port cannot be used as a general-purpose client
// for the gateway's upstreams.
func send(ctx context.Context, gatewayURL string, routes []metrics.Route, req sendRequest) ([]int, error) {
	route, err := match(routes, req.Path)
	if err != nil {
		return nil, err
	}
	method := req.Method
	if method == "" && len(route.Methods) > 0 {
		method = route.Methods[0]
	}
	if !slices.Contains(route.Methods, method) {
		return nil, errors.New("route " + route.Path + " does not allow " + method)
	}
	count := req.Count
	if count < 1 {
		count = 1
	}
	if count > maxDemoRequests {
		return nil, errors.New("at most " + strconv.Itoa(maxDemoRequests) + " requests per click")
	}

	// One click cannot run away: each request has a timeout and the burst
	// as a whole has one.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := &http.Client{
		Timeout: 5 * time.Second,
		// Show what this gateway answered, not where a redirect led.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	statuses := make([]int, 0, count)
	for range count {
		r, err := http.NewRequestWithContext(ctx, method, gatewayURL+req.Path, nil)
		if err != nil {
			return nil, errors.New("cannot build request: " + err.Error())
		}
		if req.Key != "" && route.AuthHeader != "" {
			r.Header.Set(route.AuthHeader, req.Key)
		}
		resp, err := client.Do(r)
		if err != nil {
			// The gateway itself did not answer (it is down, or we ran out
			// of time). Report it as a zero and stop.
			statuses = append(statuses, 0)
			return statuses, nil
		}
		// Read and drop the body so the connection can be reused; the
		// client's own timeout bounds a response that never ends.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		statuses = append(statuses, resp.StatusCode)
	}
	return statuses, nil
}

// match finds the route that would serve path, the same way the gateway does:
// longest configured path that is a prefix on a segment boundary.
func match(routes []metrics.Route, path string) (metrics.Route, error) {
	if !strings.HasPrefix(path, "/") {
		return metrics.Route{}, errors.New("path must start with \"/\"")
	}
	best := -1
	for i, rt := range routes {
		if rt.Path == "/" || path == rt.Path || strings.HasPrefix(path, rt.Path+"/") {
			if best < 0 || len(rt.Path) > len(routes[best].Path) {
				best = i
			}
		}
	}
	if best < 0 {
		return metrics.Route{}, errors.New("no configured route serves " + path)
	}
	return routes[best], nil
}
