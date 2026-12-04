// Package transform changes request and response headers as configured in a
// route's request_transform and response_transform blocks. Nothing is
// buffered: response headers are changed at the moment they are sent, so
// streamed responses (SSE) still stream.
package transform

import (
	"net/http"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
)

// Values a header can take from the request instead of a fixed string.
const (
	requestTime  = "$request_time"  // when the gateway received the request (RFC 3339, UTC)
	responseTime = "$response_time" // when the gateway sent the response headers
	routePath    = "$route_path"    // the matched route's configured path
)

// RequestHeaders removes then adds request headers before forwarding.
func RequestHeaders(cfg config.HeaderTransform, route string, now func() time.Time) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received := now()
			for _, name := range cfg.Remove {
				r.Header.Del(name)
			}
			for name, value := range cfg.Add {
				r.Header.Set(name, expand(value, route, received, received))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ResponseHeaders removes then adds response headers, including on errors
// the gateway itself generates (502, 504), so the client always sees the
// same headers from this route.
func ResponseHeaders(cfg config.HeaderTransform, route string, now func() time.Time) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hw := &headerWriter{ResponseWriter: w, cfg: cfg, route: route, now: now, received: now()}
			next.ServeHTTP(hw, r)
		})
	}
}

// headerWriter applies the transform just before the status line and
// headers go out, the last moment they can still change.
type headerWriter struct {
	http.ResponseWriter
	cfg      config.HeaderTransform
	route    string
	now      func() time.Time
	received time.Time
	sent     bool
}

func (h *headerWriter) WriteHeader(code int) {
	if !h.sent {
		h.sent = true
		header := h.Header()
		for _, name := range h.cfg.Remove {
			header.Del(name)
		}
		for name, value := range h.cfg.Add {
			header.Set(name, expand(value, h.route, h.received, h.now()))
		}
	}
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerWriter) Write(b []byte) (int, error) {
	if !h.sent {
		h.WriteHeader(http.StatusOK)
	}
	return h.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer to flush streams
// and lets the access log's recorder be found.
func (h *headerWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

func expand(value, route string, received, responded time.Time) string {
	switch value {
	case requestTime:
		return received.UTC().Format(time.RFC3339)
	case responseTime:
		return responded.UTC().Format(time.RFC3339)
	case routePath:
		return route
	}
	return value
}
