// Package respond writes the gateway's own responses. Every error the gateway
// generates (as opposed to passing through from an upstream) has the same JSON
// shape: {"error": "<code>", "message": "<human readable>"}.
package respond

import (
	"encoding/json"
	"net/http"
)

// JSON writes v as a JSON response with the given status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Error writes a gateway error, e.g. Error(w, 404, "not_found", "no route matches /x").
// It also reports code to the access log as the request's outcome.
func Error(w http.ResponseWriter, status int, code, message string) {
	setOutcome(w, code)
	JSON(w, status, map[string]string{"error": code, "message": message})
}

// Outcome reports why the gateway answered this way without writing anything,
// for the one response that cannot use Error because the config documents its
// exact body: the circuit breaker's 503.
func Outcome(w http.ResponseWriter, code string) { setOutcome(w, code) }

// setOutcome finds the access-log recorder, which may be wrapped by other
// ResponseWriters, and tells it why the gateway answered this way.
func setOutcome(w http.ResponseWriter, code string) {
	for {
		if s, ok := w.(interface{ SetOutcome(string) }); ok {
			s.SetOutcome(code)
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}
