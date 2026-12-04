// Package auth checks API keys before a request reaches anything else in a
// route's pipeline.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/respond"
)

// APIKey returns middleware that requires one of cfg.Keys in header cfg.Header.
// Missing key: 401. Wrong key: 403. The key header is removed before the
// request is forwarded, so upstreams never see client secrets.
func APIKey(cfg config.Auth) func(http.Handler) http.Handler {
	// Keys are compared as SHA-256 hashes so every comparison takes the same
	// time regardless of key length or how many leading bytes match.
	hashes := make([][32]byte, len(cfg.Keys))
	for i, k := range cfg.Keys {
		hashes[i] = sha256.Sum256([]byte(k))
	}
	header := http.CanonicalHeaderKey(cfg.Header)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			values := r.Header.Values(header)
			if len(values) == 0 || values[0] == "" {
				w.Header().Set("WWW-Authenticate", `ApiKey header="`+header+`"`)
				respond.Error(w, http.StatusUnauthorized, "unauthorized", "missing API key in "+header)
				return
			}
			// More than one key header is ambiguous: which one would an
			// upstream trust? Reject rather than guess.
			if len(values) > 1 || !valid(hashes, values[0]) {
				respond.Error(w, http.StatusForbidden, "forbidden", "invalid API key")
				return
			}
			r.Header.Del(header)
			next.ServeHTTP(w, r)
		})
	}
}

// valid checks every key, without stopping at the first match, so timing
// does not reveal which key matched.
func valid(hashes [][32]byte, key string) bool {
	got := sha256.Sum256([]byte(key))
	ok := 0
	for _, h := range hashes {
		ok |= subtle.ConstantTimeCompare(got[:], h[:])
	}
	return ok == 1
}
