package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/gateway"
	"github.com/scottopolis/gatewaykit/internal/metrics"
	"github.com/scottopolis/gatewaykit/internal/testutil"
)

// liveGateway starts a real gateway with metrics, and an admin page in front
// of the same metrics, so the tests exercise the whole path: a request through
// the gateway must show up on the page.
func liveGateway(t *testing.T, yaml string, ups ...*testutil.Upstream) (gw, adm *httptest.Server) {
	t.Helper()
	for _, u := range ups {
		yaml = strings.ReplaceAll(yaml, "$"+u.Name, u.URL)
	}
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	live := metrics.New(nil)
	g, err := gateway.New(cfg, gateway.Options{Metrics: live})
	if err != nil {
		t.Fatal(err)
	}
	gw = httptest.NewServer(g)
	t.Cleanup(gw.Close)
	adm = httptest.NewServer(Handler(Options{Metrics: live, ConfigPath: "test.yaml", GatewayURL: gw.URL}))
	t.Cleanup(adm.Close)
	return gw, adm
}

func fetchStatus(t *testing.T, adm *httptest.Server) map[string]any {
	t.Helper()
	resp, err := http.Get(adm.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAdmin_ShowsRoutesFromTheActiveConfig(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	_, adm := liveGateway(t, `
routes:
  - path: /api/internal
    methods: [GET, POST]
    upstream: {url: "$up", timeout: 5s}
    auth: {type: api_key, header: X-API-Key, keys: ["secret-key-value"]}
    circuit_breaker: {threshold: 5, window: 60s, cooldown: 30s}
`, up)

	s := fetchStatus(t, adm)
	if s["config_path"] != "test.yaml" {
		t.Errorf("config_path = %v", s["config_path"])
	}
	routes, _ := s["routes"].([]any)
	if len(routes) != 1 {
		t.Fatalf("routes = %v", s["routes"])
	}
	r, _ := routes[0].(map[string]any)
	if r["path"] != "/api/internal" || r["timeout"] != "5s" {
		t.Errorf("route = %+v", r)
	}
	// The page shows the stages that were actually built for this route.
	stages, _ := json.Marshal(r["stages"])
	if string(stages) != `["auth"]` {
		t.Errorf("stages = %s, want the auth stage the pipeline built", stages)
	}
	state, _ := r["state"].(map[string]any)
	if state["breaker"] != "closed" {
		t.Errorf("a fresh breaker should read closed, got %v", state["breaker"])
	}
	// Reported in Go's canonical header form, which is what a client sends.
	if r["auth_header"] != "X-Api-Key" {
		t.Errorf("auth_header = %v", r["auth_header"])
	}
	// The keys themselves must never reach the admin page.
	body, _ := json.Marshal(s)
	if strings.Contains(string(body), "secret-key-value") {
		t.Error("the snapshot contains an API key")
	}
}

func TestAdmin_CountsRequestsThatWentThroughTheGateway(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	gw, adm := liveGateway(t, `
routes:
  - path: /api/users
    methods: [GET]
    upstream: {url: "$up"}
    rate_limit: {requests: 2, window: 60s, strategy: fixed_window, per: ip}
`, up)

	// Three requests at a limit of 2: two proxied, one rejected with 429.
	for range 3 {
		resp, err := http.Get(gw.URL + "/api/users/1")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	resp, err := http.Get(gw.URL + "/nope") // no route matches
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	s := fetchStatus(t, adm)
	if s["total_requests"] != float64(4) {
		t.Errorf("total_requests = %v, want 4", s["total_requests"])
	}
	r := s["routes"].([]any)[0].(map[string]any)
	c := r["counts"].(map[string]any)
	if c["requests"] != float64(3) || c["s2xx"] != float64(2) || c["rate_limited"] != float64(1) {
		t.Errorf("counts = %+v, want 3 requests, 2 proxied, 1 rate limited", c)
	}
	if un := s["unrouted"].(map[string]any); un["requests"] != float64(1) {
		t.Errorf("unrouted = %+v, want the one request that matched no route", un)
	}
	recent := s["recent"].([]any)
	if len(recent) != 4 {
		t.Fatalf("recent holds %d requests, want 4", len(recent))
	}
	newest := recent[0].(map[string]any)
	if newest["path"] != "/nope" || newest["status"] != float64(404) {
		t.Errorf("newest request = %+v, want the 404 first", newest)
	}
	// The request that was proxied names the upstream it reached; the one
	// rejected by the rate limiter never had one.
	proxied := recent[3].(map[string]any)
	if proxied["upstream"] == "" || proxied["attempts"] != float64(1) {
		t.Errorf("proxied request = %+v, want the target it reached", proxied)
	}
	if limited := recent[1].(map[string]any); limited["upstream"] != "" {
		t.Errorf("a rate-limited request reached no upstream, got %+v", limited)
	}
}

func TestAdmin_DemoButtonsComeFromTheConfig(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	_, adm := liveGateway(t, `
routes:
  - path: /a
    methods: [GET]
    upstream: {url: "$up"}
    rate_limit: {requests: 3, window: 60s}
  - path: /b
    methods: [POST]
    upstream: {url: "$up"}
    retry: {attempts: 3}
    circuit_breaker: {threshold: 4, window: 60s, cooldown: 30s}
`, up)

	var got []Demo
	raw, _ := json.Marshal(fetchStatus(t, adm)["demos"])
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	// One button per configured feature: rate limit on /a (limit + 5), the
	// breaker on /b (threshold + 2), and the retry on /b. No load-balancing
	// button, because no route in this config has two targets.
	want := []Demo{
		{Label: "Send 8 to /a (expect 429)", Path: "/a", Method: "GET", Count: 8},
		{Label: "Fail /b 6 times (trip breaker)", Path: "/b/status/503", Method: "POST", Count: 6},
		{Label: "Hit a flaky upstream on /b (retry)", Path: "/b/flaky", Method: "POST", Count: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("demos = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("demo %d =\n%+v\nwant\n%+v", i, got[i], want[i])
		}
	}
}

func TestAdmin_DemoRequestsReachTheGatewayAndAreCounted(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	_, adm := liveGateway(t, `
routes:
  - path: /a
    methods: [GET]
    upstream: {url: "$up"}
    rate_limit: {requests: 2, window: 60s, strategy: fixed_window, per: ip}
`, up)

	resp, err := http.Post(adm.URL+"/api/send", "application/json",
		strings.NewReader(`{"path": "/a", "method": "GET", "count": 4}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Statuses []int }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	// The limit is 2 per 60s, so a burst of 4 is 200, 200, 429, 429.
	want := []int{200, 200, 429, 429}
	if len(out.Statuses) != 4 {
		t.Fatalf("statuses = %v", out.Statuses)
	}
	for i := range want {
		if out.Statuses[i] != want[i] {
			t.Fatalf("statuses = %v, want %v", out.Statuses, want)
		}
	}
	if n := len(up.Requests()); n != 2 {
		t.Errorf("upstream saw %d requests, want only the 2 within the limit", n)
	}
	if got := fetchStatus(t, adm)["total_requests"]; got != float64(4) {
		t.Errorf("total_requests = %v, want the 4 demo requests", got)
	}
}

// The admin port must not be usable as a general client for the gateway's
// upstreams: it only sends what a configured route already serves.
func TestAdmin_SendRejectsAnythingOutsideTheConfig(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	_, adm := liveGateway(t, "routes:\n  - {path: /a, methods: [GET], upstream: {url: \"$up\"}}\n", up)

	cases := []struct{ name, body, want string }{
		{"no route", `{"path": "/elsewhere"}`, "no configured route serves"},
		{"relative path", `{"path": "a"}`, `must start with "/"`},
		{"method not allowed", `{"path": "/a", "method": "DELETE"}`, "does not allow DELETE"},
		{"too many requests", `{"path": "/a", "count": 5000}`, "at most 50"},
		{"not json", `nonsense`, "body must be JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(adm.URL+"/api/send", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body map[string]string
			json.NewDecoder(resp.Body).Decode(&body)
			if resp.StatusCode != 400 || !strings.Contains(body["message"], tc.want) {
				t.Errorf("got %d %v, want 400 mentioning %q", resp.StatusCode, body, tc.want)
			}
		})
	}
	if n := len(up.Requests()); n != 0 {
		t.Errorf("a rejected demo request still reached the upstream %d times", n)
	}
}

// Without a gateway URL (the page is read-only), demo traffic is off.
func TestAdmin_SendIsOffWithoutAGatewayURL(t *testing.T) {
	adm := httptest.NewServer(Handler(Options{Metrics: metrics.New(nil)}))
	defer adm.Close()

	if demos := fetchStatus(t, adm)["demos"]; demos != nil {
		t.Errorf("demos = %v, want none", demos)
	}
	resp, err := http.Post(adm.URL+"/api/send", "application/json", strings.NewReader(`{"path": "/a"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("POST /api/send = %d, want 404 when disabled", resp.StatusCode)
	}
}

func TestAdmin_ServesThePageAnd404sAnythingElse(t *testing.T) {
	adm := httptest.NewServer(Handler(Options{Metrics: metrics.New(nil)}))
	defer adm.Close()

	resp, err := http.Get(adm.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(page), "<title>GatewayKit admin</title>") {
		t.Errorf("GET / = %d, %d bytes", resp.StatusCode, len(page))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content-type = %q", ct)
	}
	resp, err = http.Get(adm.URL + "/api/nope")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("unknown endpoint = %d, want 404", resp.StatusCode)
	}
}
