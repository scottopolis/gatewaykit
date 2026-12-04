package gateway

import (
	"net/http"
	"testing"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

const authConfig = `
routes:
  - path: /api/internal
    methods: [GET, POST]
    upstream: {url: "$internal"}
    auth: {type: api_key, header: X-API-Key, keys: ["sk_live_abc123", "sk_live_def456"]}
  - path: /api
    methods: [GET]
    upstream: {url: "$public"}
`

func authRequest(t *testing.T, url string, keys ...string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	for _, k := range keys {
		req.Header.Add("X-API-Key", k)
	}
	return doReq(t, req)
}

func TestAuth_RejectsMissingAndInvalidKeys(t *testing.T) {
	internal := testutil.NewUpstream(t, "internal")
	public := testutil.NewUpstream(t, "public")
	gw := startGateway(t, authConfig, nil, internal, public)

	cases := []struct {
		name   string
		keys   []string
		status int
		code   string
	}{
		{"missing", nil, 401, "unauthorized"},
		{"empty", []string{""}, 401, "unauthorized"},
		{"wrong", []string{"sk_live_nope"}, 403, "forbidden"},
		{"prefix of a valid key", []string{"sk_live_abc"}, 403, "forbidden"},
		{"valid key plus suffix", []string{"sk_live_abc123x"}, 403, "forbidden"},
		{"different case", []string{"SK_LIVE_ABC123"}, 403, "forbidden"},
		{"valid key sent twice with a bad one", []string{"sk_live_abc123", "bad"}, 403, "forbidden"},
	}
	for _, tc := range cases {
		resp, body := authRequest(t, gw.URL+"/api/internal/secrets", tc.keys...)
		if resp.StatusCode != tc.status || body["error"] != tc.code {
			t.Errorf("%s: got %d %v, want %d %s", tc.name, resp.StatusCode, body, tc.status, tc.code)
		}
	}
	if resp, _ := authRequest(t, gw.URL+"/api/internal"); resp.Header.Get("WWW-Authenticate") == "" {
		t.Error("401 should say which header carries the key")
	}
	if n := len(internal.Requests()); n != 0 {
		t.Errorf("upstream received %d unauthenticated requests", n)
	}
}

func TestAuth_AcceptsEachValidKeyAndStripsItBeforeForwarding(t *testing.T) {
	internal := testutil.NewUpstream(t, "internal")
	public := testutil.NewUpstream(t, "public")
	gw := startGateway(t, authConfig, nil, internal, public)

	for _, key := range []string{"sk_live_abc123", "sk_live_def456"} {
		resp, body := authRequest(t, gw.URL+"/api/internal/x", key)
		if resp.StatusCode != 200 || body["upstream"] != "internal" {
			t.Fatalf("key %s: got %d %v", key, resp.StatusCode, body)
		}
		if got := internal.Last(t).Header.Get("X-API-Key"); got != "" {
			t.Errorf("upstream received the API key %q", got)
		}
	}
	// The header name is case-insensitive on the wire, as HTTP requires.
	req, _ := http.NewRequest("GET", gw.URL+"/api/internal", nil)
	req.Header["x-api-key"] = []string{"sk_live_abc123"}
	if resp, _ := doReq(t, req); resp.StatusCode != 200 {
		t.Errorf("lower-case header name: got %d", resp.StatusCode)
	}
}

// A request must not reach the protected upstream by looking like the public
// route, nor reach the public route's upstream by looking like the protected one.
func TestAuth_CannotBeBypassedWithPathTricks(t *testing.T) {
	internal := testutil.NewUpstream(t, "internal")
	public := testutil.NewUpstream(t, "public")
	gw := startGateway(t, authConfig, nil, internal, public)

	for _, p := range []string{
		"/api/x/../internal",
		"/api//internal",
		"/api/%2e%2e/api/internal",
		"/api/x%2F..%2Finternal",
		"/api/x/%252e%252e/internal",
	} {
		resp, _ := rawGet(t, gw.URL, p)
		if resp.StatusCode != 400 {
			t.Errorf("%s -> %d, want 400", p, resp.StatusCode)
		}
	}
	// Prefix lookalikes go to the public route, never the protected one.
	for _, p := range []string{"/api/internalx", "/api/internal-admin", "/api/INTERNAL"} {
		resp, body := authRequest(t, gw.URL+p)
		if resp.StatusCode != 200 || body["upstream"] != "public" {
			t.Errorf("%s -> %d %v, want the public upstream", p, resp.StatusCode, body)
		}
	}
	if n := len(internal.Requests()); n != 0 {
		t.Errorf("protected upstream received %d requests without a key", n)
	}
}

func TestAuth_RunsBeforeMethodIsForwardedAndAfterMethodCheck(t *testing.T) {
	internal := testutil.NewUpstream(t, "internal")
	public := testutil.NewUpstream(t, "public")
	gw := startGateway(t, authConfig, nil, internal, public)

	// 405 is about the route, not the caller, so it does not need a key.
	if resp, _ := do(t, "DELETE", gw.URL+"/api/internal"); resp.StatusCode != 405 {
		t.Errorf("DELETE without key -> %d, want 405", resp.StatusCode)
	}
	if resp, _ := do(t, "POST", gw.URL+"/api/internal"); resp.StatusCode != 401 {
		t.Errorf("POST without key -> %d, want 401", resp.StatusCode)
	}
}

// Found by the attack subagent: a key sent to a public route was forwarded.
func TestAuth_KeySentToPublicRouteNeverReachesItsUpstream(t *testing.T) {
	internal := testutil.NewUpstream(t, "internal")
	public := testutil.NewUpstream(t, "public")
	gw := startGateway(t, authConfig, nil, internal, public)
	if resp, _ := authRequest(t, gw.URL+"/api/users", "sk_live_abc123"); resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	if got := public.Last(t).Header.Get("X-API-Key"); got != "" {
		t.Errorf("public upstream received the API key %q", got)
	}
}
