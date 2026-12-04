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

// Review finding: two protected routes sharing one header name (in any
// casing) must each accept their own keys, and a public route still never
// forwards either key.
func TestAuth_ProtectedRoutesSharingAHeaderBothWork(t *testing.T) {
	a := testutil.NewUpstream(t, "a")
	b := testutil.NewUpstream(t, "b")
	pub := testutil.NewUpstream(t, "pub")
	gw := startGateway(t, `
routes:
  - {path: /a, methods: [GET], upstream: {url: "$a"}, auth: {type: api_key, header: X-API-Key, keys: [ka]}}
  - {path: /b, methods: [GET], upstream: {url: "$b"}, auth: {type: api_key, header: x-api-key, keys: [kb]}}
  - {path: /pub, methods: [GET], upstream: {url: "$pub"}}
`, nil, a, b, pub)
	for _, tc := range []struct{ path, key string }{{"/a", "ka"}, {"/b", "kb"}} {
		resp, _ := authRequest(t, gw.URL+tc.path, tc.key)
		if resp.StatusCode != 200 {
			t.Errorf("%s with its own key: %d, want 200", tc.path, resp.StatusCode)
		}
	}
	if resp, _ := authRequest(t, gw.URL+"/b", "ka"); resp.StatusCode != 403 {
		t.Errorf("/b with /a's key: %d, want 403", resp.StatusCode)
	}
	authRequest(t, gw.URL+"/pub", "ka")
	if got := pub.Last(t).Header.Get("X-API-Key"); got != "" {
		t.Errorf("public upstream received %q", got)
	}
}
