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
func Error(w http.ResponseWriter, status int, code, message string) {
	JSON(w, status, map[string]string{"error": code, "message": message})
}
