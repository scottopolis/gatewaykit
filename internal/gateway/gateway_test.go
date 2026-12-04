package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/testutil"
)

// fakeClock is a clock tests move forward by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// startGateway builds a gateway from YAML, replacing $NAME placeholders with
// the URLs of the given upstreams, and serves it over real HTTP.
func startGateway(t *testing.T, yaml string, clock *fakeClock, ups ...*testutil.Upstream) *httptest.Server {
	t.Helper()
	for _, u := range ups {
		yaml = strings.ReplaceAll(yaml, "$"+u.Name, u.URL)
	}
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{}
	if clock != nil {
		opts.Now = clock.Now
	}
	g, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, method, url string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	return resp, body
}

func TestHealth_ReportsUptimeRegardlessOfRoutes(t *testing.T) {
	clock := newFakeClock()
	// A catch-all route must not swallow /health.
	gw := startGateway(t, "routes:\n  - {path: /, methods: [GET], upstream: {url: \"http://127.0.0.1:1\"}}\n", clock)

	clock.Advance(90*time.Second + 900*time.Millisecond)
	resp, body := do(t, "GET", gw.URL+"/health")
	if resp.StatusCode != 200 || body["status"] != "healthy" || body["uptime_seconds"] != float64(90) {
		t.Errorf("got %d %v, want 200 healthy with uptime 90", resp.StatusCode, body)
	}
	if resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("content-type = %q", resp.Header.Get("Content-Type"))
	}
	if resp, _ := do(t, "POST", gw.URL+"/health"); resp.StatusCode != 405 {
		t.Errorf("POST /health = %d, want 405", resp.StatusCode)
	}
}

func TestRouting_LongestPrefixOnSegmentBoundary(t *testing.T) {
	users := testutil.NewUpstream(t, "users")
	admin := testutil.NewUpstream(t, "admin")
	root := testutil.NewUpstream(t, "root")
	gw := startGateway(t, `
routes:
  - {path: /api/users, methods: [GET], upstream: {url: "$users"}}
  - {path: /api/users/admin, methods: [GET], upstream: {url: "$admin"}}
  - {path: /, methods: [GET], upstream: {url: "$root"}}
`, nil, users, admin, root)

	cases := map[string]string{
		"/api/users":         "users",
		"/api/users/":        "users",
		"/api/users/42":      "users",
		"/api/users/admin":   "admin",
		"/api/users/admin/x": "admin",
		"/api/usersx":        "root", // not a segment boundary
		"/api/users-admin":   "root",
		"/":                  "root",
		"/API/users":         "root", // matching is case-sensitive
	}
	for path, want := range cases {
		resp, body := do(t, "GET", gw.URL+path)
		if resp.StatusCode != 200 || body["upstream"] != want {
			t.Errorf("%s -> %d %v, want upstream %s", path, resp.StatusCode, body["upstream"], want)
		}
	}
}

func TestRouting_UnmatchedPathIs404(t *testing.T) {
	up := testutil.NewUpstream(t, "users")
	gw := startGateway(t, "routes:\n  - {path: /api/users, methods: [GET], upstream: {url: \"$users\"}}\n", nil, up)
	for _, p := range []string{"/", "/api", "/api/usersx", "/api/orders"} {
		resp, body := do(t, "GET", gw.URL+p)
		if resp.StatusCode != 404 || body["error"] != "not_found" {
			t.Errorf("%s -> %d %v, want 404", p, resp.StatusCode, body)
		}
	}
	if n := len(up.Requests()); n != 0 {
		t.Errorf("upstream received %d requests for unmatched paths", n)
	}
}

func TestRouting_DisallowedMethodIs405WithAllowHeader(t *testing.T) {
	up := testutil.NewUpstream(t, "products")
	gw := startGateway(t, "routes:\n  - {path: /api/products, methods: [get, head], upstream: {url: \"$products\"}}\n", nil, up)

	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		resp, body := do(t, m, gw.URL+"/api/products/1")
		if resp.StatusCode != 405 || body["error"] != "method_not_allowed" || resp.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s -> %d %v allow=%q", m, resp.StatusCode, body, resp.Header.Get("Allow"))
		}
	}
	if resp, _ := do(t, "GET", gw.URL+"/api/products/1"); resp.StatusCode != 200 {
		t.Errorf("GET -> %d, want 200", resp.StatusCode)
	}
	if n := len(up.Requests()); n != 1 {
		t.Errorf("upstream received %d requests, want only the GET", n)
	}
}

// Path tricks must not let a request be matched as one route but reach the
// upstream as a different path.
func TestRouting_RejectsNonCanonicalPaths(t *testing.T) {
	up := testutil.NewUpstream(t, "public")
	gw := startGateway(t, "routes:\n  - {path: /, methods: [GET], upstream: {url: \"$public\"}}\n", nil, up)

	for _, p := range []string{
		"/api/public/../internal",
		"/api/public/./x",
		"/api//internal",
		"/api/public%2F..%2Finternal",
		"/api/public%2finternal",
		"/api/%2e%2e/internal",
		"/api/public/%252e%252e/internal", // double-encoded: decodes once to %2e%2e
	} {
		// Send the path exactly as written; Go's client would clean it.
		resp, body := rawGet(t, gw.URL, p)
		if resp.StatusCode != 400 || body["error"] != "bad_request" {
			t.Errorf("%s -> %d %v, want 400", p, resp.StatusCode, body)
		}
	}
	if n := len(up.Requests()); n != 0 {
		t.Errorf("upstream received %d non-canonical requests", n)
	}
}

func rawGet(t *testing.T, base, rawPath string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", base, nil)
	req.URL.Opaque = rawPath // sent on the request line unmodified
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp, body
}

func TestGateway_PanicBecomes500AndServerKeepsRunning(t *testing.T) {
	cfg, _ := config.Parse([]byte("routes:\n  - {path: /, methods: [GET], upstream: {url: \"http://u\"}}\n"))
	g, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	g.routes[0].handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	srv := httptest.NewServer(g)
	defer srv.Close()

	resp, body := do(t, "GET", srv.URL+"/x")
	if resp.StatusCode != 500 || body["error"] != "internal_error" {
		t.Errorf("got %d %v, want 500", resp.StatusCode, body)
	}
	if resp, _ := do(t, "GET", srv.URL+"/health"); resp.StatusCode != 200 {
		t.Error("gateway should keep serving after a panic")
	}
}

func FuzzRouting_NeverPanics(f *testing.F) {
	for _, s := range []string{"/", "/api/users/1", "/api/../x", "//", "/%2e", "/api/users/"} {
		f.Add(s)
	}
	cfg, _ := config.Parse([]byte("routes:\n  - {path: /api/users, methods: [GET], upstream: {url: \"http://u\"}}\n  - {path: /api, methods: [GET], upstream: {url: \"http://u\"}}\n"))
	g, _ := New(cfg, Options{})
	f.Fuzz(func(t *testing.T, p string) {
		u := &url.URL{Path: p}
		// Any path that passes the canonical check must not contain dot
		// segments or empty segments that an upstream could resolve.
		if isCanonical(u) && (strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || strings.Contains(p, "//")) {
			t.Fatalf("%q passed the canonical check", p)
		}
		if rt := g.match(p); rt != nil && !(p == rt.path || strings.HasPrefix(p, rt.path+"/")) {
			t.Fatalf("%q matched %q off a segment boundary", p, rt.path)
		}
	})
}

func TestGateway_AccessLogOneLinePerRequestWithoutSecrets(t *testing.T) {
	up := testutil.NewUpstream(t, "users")
	cfg, err := config.Parse([]byte("routes:\n  - {path: /api/users, methods: [GET], upstream: {url: \"" + up.URL + "\"}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	g, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&buf, nil))})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/api/users/1", nil)
	req.Header.Set("X-API-Key", "sk_secret_value")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	do(t, "DELETE", srv.URL+"/api/users")
	do(t, "GET", srv.URL+"/nope")

	if resp.Header.Get("X-Request-ID") == "" || up.Last(t).Header.Get("X-Request-ID") != resp.Header.Get("X-Request-ID") {
		t.Error("the same X-Request-ID must go to the client and the upstream")
	}
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "request" {
			lines = append(lines, m)
		}
	}
	want := []struct {
		status  float64
		outcome string
		route   string
	}{{200, "proxied", "/api/users"}, {405, "method_not_allowed", "/api/users"}, {404, "not_found", ""}}
	if len(lines) != len(want) {
		t.Fatalf("got %d request log lines, want %d:\n%s", len(lines), len(want), buf.String())
	}
	for i, w := range want {
		l := lines[i]
		if l["status"] != w.status || l["outcome"] != w.outcome || l["route"] != w.route {
			t.Errorf("line %d = %v, want status %v outcome %s route %q", i, l, w.status, w.outcome, w.route)
		}
	}
	if strings.Contains(buf.String(), "sk_secret_value") {
		t.Error("header values such as API keys must never be logged")
	}
}

func TestGateway_PanicAfterResponseStartedAbortsConnection(t *testing.T) {
	cfg, _ := config.Parse([]byte("routes:\n  - {path: /, methods: [GET], upstream: {url: \"http://u\"}}\n"))
	g, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	g.routes[0].handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		io.WriteString(w, "partial")
		panic("boom")
	})
	srv := httptest.NewServer(g)
	defer srv.Close()

	// The client must see a broken response: either the connection drops
	// before headers arrive (they may still be buffered) or mid-body.
	resp, err := http.Get(srv.URL + "/x")
	if err != nil {
		return
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil {
		t.Fatalf("want a broken body, got complete %q", body)
	}
	if strings.Contains(string(body), "internal_error") {
		t.Error("error JSON must not be appended to a started response")
	}
}

// syncBuffer is a bytes.Buffer safe for the logger and the test to share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func doReq(t *testing.T, req *http.Request) (*http.Response, map[string]any) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	return resp, body
}
