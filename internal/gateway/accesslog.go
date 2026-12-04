package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/scottopolis/gatewaykit/internal/metrics"
	"github.com/scottopolis/gatewaykit/internal/proxy"
)

// recorder remembers what the gateway answered so the access log can report
// it. It wraps the client's ResponseWriter without buffering anything.
type recorder struct {
	http.ResponseWriter
	status   int
	outcome  string // gateway error code, set through respond.Error
	route    string
	upstream string // host of the target the proxy used, set through SetUpstream
	attempts int
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer to flush streams.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// SetOutcome is called by respond.Error with the error code it wrote.
func (r *recorder) SetOutcome(code string) { r.outcome = code }

// SetUpstream is called by the proxy with the target it is about to try.
// The last one wins, so a retried request reports where it ended up.
func (r *recorder) SetUpstream(host string, attempt int) {
	r.upstream, r.attempts = host, attempt
}

// logRequest writes one structured line per request, and records the same
// request for the admin page. It never logs header values, so API keys and
// cookies cannot leak into logs.
func (g *Gateway) logRequest(rec *recorder, r *http.Request, id string, start time.Time) {
	duration := g.now().Sub(start)
	outcome := rec.outcome
	if outcome == "" {
		outcome = "proxied"
		if rec.route == "" {
			outcome = "health"
		}
	}
	clientIP := proxy.ClientIP(r)
	g.log.Info("request",
		"request_id", id,
		"method", r.Method,
		"path", r.URL.Path,
		"route", rec.route,
		"client_ip", clientIP,
		"status", rec.status,
		"outcome", outcome,
		"upstream", rec.upstream,
		"attempts", rec.attempts,
		"duration_ms", duration.Milliseconds(),
	)
	if g.metrics != nil {
		g.metrics.Record(metrics.Event{
			Time: start, Method: r.Method, Path: r.URL.Path, Route: rec.route,
			Status: rec.status, Outcome: outcome, Duration: duration,
			Upstream: rec.upstream, Attempts: rec.attempts, ClientIP: clientIP,
		})
	}
}

// newRequestID returns a random ID. The gateway always makes its own rather
// than trusting one sent by the client.
func newRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
