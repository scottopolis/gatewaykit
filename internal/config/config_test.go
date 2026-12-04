package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestConfig_ExampleFileLoadsWithDefaults(t *testing.T) {
	cfg, err := Load("../../gateway.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.Port != 8080 || len(cfg.Routes) != 5 {
		t.Fatalf("port=%d routes=%d", cfg.Gateway.Port, len(cfg.Routes))
	}
	byPath := map[string]Route{}
	for _, r := range cfg.Routes {
		byPath[r.Path] = r
	}

	// Timeout: route override wins, otherwise the global 30s applies.
	if got := byPath["/api/orders"].Upstream.Timeout.Duration; got != 5*time.Second {
		t.Errorf("orders timeout = %v, want 5s", got)
	}
	if got := byPath["/api/users"].Upstream.Timeout.Duration; got != 30*time.Second {
		t.Errorf("users timeout = %v, want global 30s", got)
	}

	// Rate limit: route override wins, otherwise a copy of the global one.
	users := byPath["/api/users"].RateLimit
	if users.Requests != 30 || users.Strategy != "sliding_window" {
		t.Errorf("users rate limit = %+v", users)
	}
	products := byPath["/api/products"].RateLimit
	if products == nil || products.Requests != 100 || products.Window.Duration != time.Minute || products.Strategy != "fixed_window" {
		t.Errorf("products should inherit the global rate limit, got %+v", products)
	}
	if products == cfg.Gateway.GlobalRateLimit {
		t.Error("route must get its own copy of the global rate limit")
	}

	// A single url becomes one target, so the proxy only deals with targets.
	legacy := byPath["/api/legacy"].Upstream.Targets
	if len(legacy) != 1 || legacy[0].Weight != 1 || legacy[0].Parsed.Host != "localhost:3005" {
		t.Errorf("legacy targets = %+v", legacy)
	}
	prod := byPath["/api/products"].Upstream
	if len(prod.Targets) != 2 || prod.Targets[0].Weight != 3 || prod.Balance != "weighted_round_robin" {
		t.Errorf("products upstream = %+v", prod)
	}

	if a := byPath["/api/internal"].Auth; a == nil || len(a.Keys) != 2 || a.Header != "X-API-Key" {
		t.Errorf("internal auth = %+v", a)
	}
	if rt := byPath["/api/orders"].Retry; rt.Attempts != 3 || rt.InitialDelay.Duration != time.Second || len(rt.On) != 3 {
		t.Errorf("orders retry = %+v", rt)
	}
	env := byPath["/api/legacy"].ResponseTransform.Body.Envelope
	if meta, ok := env["gateway_metadata"].(map[string]any); !ok || meta["route"] != "$route_path" {
		t.Errorf("envelope = %#v", env)
	}
}

func TestConfig_AlternateFileUsesDifferentDefaults(t *testing.T) {
	cfg, err := Load("../../examples/alternate.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.Port != 9090 {
		t.Errorf("port = %d", cfg.Gateway.Port)
	}
	root, payments := cfg.Routes[0], cfg.Routes[1]
	if root.RateLimit != nil {
		t.Errorf("no global rate limit means no limit, got %+v", root.RateLimit)
	}
	if root.Upstream.Timeout.Duration != 30*time.Second {
		t.Errorf("missing global_timeout should default to 30s, got %v", root.Upstream.Timeout)
	}
	if strings.Join(root.Methods, ",") != "GET,HEAD" {
		t.Errorf("methods should be upper-cased, got %v", root.Methods)
	}
	if payments.Path != "/v2/payments" {
		t.Errorf("trailing slash should be trimmed, got %q", payments.Path)
	}
	if payments.Upstream.Targets[0].Weight != 1 || payments.Upstream.Targets[1].Weight != 2 {
		t.Errorf("weights = %+v", payments.Upstream.Targets)
	}
	if payments.RateLimit.Per != "global" {
		t.Errorf("per = %q", payments.RateLimit.Per)
	}
}

func TestConfig_RejectsInvalidConfig(t *testing.T) {
	route := func(extra string) string {
		return "routes:\n  - path: /a\n    methods: [GET]\n    upstream: {url: \"http://u\"}\n" + extra
	}
	cases := []struct {
		name, yaml, want string
	}{
		{"empty", "", "config is empty"},
		{"not yaml", "routes: [", "parse config"},
		{"extra document", route("---\nroutes: []\n"), "one YAML document"},
		{"malformed extra document", route("---\n["), "parse config"},
		{"double slash", strings.Replace(route(""), "path: /a", "path: //", 1), "must be a clean path"},
		{"target query", strings.Replace(route(""), "http://u", "http://u/base?token=x", 1), "query"},
		{"target fragment", strings.Replace(route(""), "http://u", "http://u/base#part", 1), "fragment"},
		{"target credentials", strings.Replace(route(""), "http://u", "http://name:secret@u", 1), "user info"},
		{"escaped target separator", strings.Replace(route(""), "http://u", "http://u/a%2Fb", 1), "escaped path"},
		{"unknown field (typo)", route("    auht: {type: api_key}\n"), "field auht not found"},
		{"no routes", "gateway: {port: 8080}\n", "routes: at least one route"},
		{"port out of range", "gateway: {port: 70000}\n" + route(""), "gateway.port"},
		{"duration without unit", "gateway: {global_timeout: \"30\"}\n" + route(""), "invalid duration \"30\""},
		{"negative duration", "gateway: {global_timeout: \"-1s\"}\n" + route(""), "must be positive"},
		{"path without slash", "routes:\n  - {path: api, methods: [GET], upstream: {url: \"http://u\"}}\n", "must start with \"/\""},
		{"path with dot segments", "routes:\n  - {path: /a/../b, methods: [GET], upstream: {url: \"http://u\"}}\n", "must be a clean path"},
		{"no methods", "routes:\n  - {path: /a, upstream: {url: \"http://u\"}}\n", "at least one method"},
		{"bad method", "routes:\n  - {path: /a, methods: [FETCH], upstream: {url: \"http://u\"}}\n", "unsupported method \"FETCH\""},
		{"no upstream", "routes:\n  - {path: /a, methods: [GET]}\n", "url or targets is required"},
		{"url and targets", "routes:\n  - {path: /a, methods: [GET], upstream: {url: \"http://u\", targets: [{url: \"http://v\"}]}}\n", "not both"},
		{"relative upstream url", "routes:\n  - {path: /a, methods: [GET], upstream: {url: \"localhost:3001\"}}\n", "absolute http(s) URL"},
		{"bad balance", "routes:\n  - {path: /a, methods: [GET], upstream: {targets: [{url: \"http://v\"}], balance: random}}\n", "balance"},
		{"duplicate path", route("  - {path: /a/, methods: [GET], upstream: {url: \"http://u\"}}\n"), "duplicate route path \"/a\""},
		{"bad strategy", route("    rate_limit: {requests: 1, window: 1s, strategy: token_bucket}\n"), "strategy"},
		{"bad per", route("    rate_limit: {requests: 1, window: 1s, per: user}\n"), "per"},
		{"zero requests", route("    rate_limit: {requests: 0, window: 1s}\n"), "requests: must be at least 1"},
		{"unknown auth type", route("    auth: {type: jwt, header: A, keys: [k]}\n"), "unsupported auth type \"jwt\""},
		{"auth without keys", route("    auth: {type: api_key, header: A, keys: []}\n"), "at least one key"},
		{"auth with empty key", route("    auth: {type: api_key, header: A, keys: [\"\"]}\n"), "must not be empty"},
		{"auth header not a token", route("    auth: {type: api_key, header: \"X Key\", keys: [k]}\n"), "not a valid HTTP header name"},
		{"auth header set by gateway", route("    auth: {type: api_key, header: x-request-id, keys: [k]}\n"), "set by the gateway"},
		{"retry zero attempts", route("    retry: {attempts: 0}\n"), "attempts"},
		{"retry on success status", route("    retry: {attempts: 2, on: [200]}\n"), "not an error status"},
		{"breaker without cooldown", route("    circuit_breaker: {threshold: 5, window: 60s}\n"), "cooldown: is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestConfig_ExplicitEmptyRetryOnMeansNoStatuses(t *testing.T) {
	cfg, err := Parse([]byte("routes:\n  - {path: /a, methods: [GET], upstream: {url: \"http://u\"}, retry: {attempts: 3, on: []}}\n  - {path: /b, methods: [GET], upstream: {url: \"http://u\"}, retry: {attempts: 3}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if on := cfg.Routes[0].Retry.On; len(on) != 0 {
		t.Errorf("explicit on: [] became %v", on)
	}
	if on := cfg.Routes[1].Retry.On; len(on) != 3 {
		t.Errorf("omitted on should default to 502,503,504, got %v", on)
	}
}

func TestConfig_ReportsAllProblemsAtOnce(t *testing.T) {
	_, err := Parse([]byte("gateway: {port: -1}\nroutes:\n  - {path: x, methods: [GET], upstream: {url: \"ftp://u\"}}\n"))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"gateway.port", "routes[0].path", "routes[0].upstream.url"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %s:\n%v", want, err)
		}
	}
}

func FuzzConfig_ParseNeverPanics(f *testing.F) {
	example, err := os.ReadFile("../../gateway.yaml")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(example)
	f.Add([]byte("routes:\n  - {path: /, methods: [GET], upstream: {url: \"http://u\"}}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := Parse(data)
		if err == nil && len(cfg.Routes) == 0 {
			t.Fatal("a valid config must have routes")
		}
	})
}
