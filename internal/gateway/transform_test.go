package gateway

import (
	"bufio"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

const headerTransformConfig = `
routes:
  - path: /api/legacy
    methods: [GET]
    strip_prefix: true
    upstream: {url: "$legacy"}
    request_transform:
      headers:
        add: {X-Gateway: gatewaykit, X-Request-Start: $request_time, X-Debug: added-after-remove}
        remove: [X-Debug, x-internal]
    response_transform:
      headers:
        add: {X-Served-By: gatewaykit, X-Route: $route_path, X-Served-At: $response_time}
        remove: [Server, X-Powered-By]
`

func TestHeaderTransform_RequestAndResponseHeaders(t *testing.T) {
	clock := newFakeClock() // 2026-01-01T00:00:00Z
	legacy := testutil.NewUpstream(t, "legacy")
	legacy.Handle(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "nginx/1.2")
		w.Header().Set("X-Powered-By", "PHP/5")
		w.Header().Set("X-Kept", "yes")
		clock.Advance(2 * time.Second) // the upstream takes 2s to answer
		io.WriteString(w, "ok")
	})
	gw := startGateway(t, headerTransformConfig, clock, legacy)

	req, _ := http.NewRequest("GET", gw.URL+"/api/legacy/v1/data", nil)
	req.Header.Set("X-Debug", "client-secret-debug")
	req.Header.Set("X-Internal", "1")
	req.Header.Set("X-Other", "kept")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	got := legacy.Last(t)
	if got.Path != "/v1/data" {
		t.Errorf("path = %s", got.Path)
	}
	want := map[string]string{
		"X-Gateway":       "gatewaykit",
		"X-Request-Start": "2026-01-01T00:00:00Z",
		"X-Internal":      "",                   // removed, case-insensitively
		"X-Debug":         "added-after-remove", // remove runs before add
		"X-Other":         "kept",
	}
	for name, v := range want {
		if got.Header.Get(name) != v {
			t.Errorf("upstream %s = %q, want %q", name, got.Header.Get(name), v)
		}
	}
	if vals := got.Header.Values("X-Debug"); len(vals) != 1 {
		t.Errorf("the client's X-Debug must be removed, upstream saw %v", vals)
	}

	wantResp := map[string]string{
		"Server":       "",
		"X-Powered-By": "",
		"X-Kept":       "yes",
		"X-Served-By":  "gatewaykit",
		"X-Route":      "/api/legacy",
		"X-Served-At":  "2026-01-01T00:00:02Z", // response time, not request time
	}
	for name, v := range wantResp {
		if resp.Header.Get(name) != v {
			t.Errorf("response %s = %q, want %q", name, resp.Header.Get(name), v)
		}
	}
}

func TestHeaderTransform_AppliesToGatewayErrorsAndKeepsStreaming(t *testing.T) {
	legacy := testutil.NewUpstream(t, "legacy")
	next := make(chan struct{})
	legacy.Handle(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-next:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: two\n\n")
	})
	gw := startGateway(t, headerTransformConfig, nil, legacy)

	resp, err := http.Get(gw.URL + "/api/legacy/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("X-Served-By") != "gatewaykit" {
		t.Error("streamed response should be transformed too")
	}
	// The first event arrives while the upstream is still holding the stream
	// open: the transform did not buffer the body.
	lines := bufio.NewScanner(resp.Body)
	done := make(chan bool, 1)
	go func() { done <- lines.Scan() && lines.Text() == "data: one" }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatalf("first line = %q", lines.Text())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first event did not arrive: the response was buffered")
	}
	close(next)

	// A gateway-generated 502 carries the route's response headers too.
	legacy.Close()
	resp2, body := do(t, "GET", gw.URL+"/api/legacy/x")
	if resp2.StatusCode != 502 || body["error"] != "bad_gateway" || resp2.Header.Get("X-Served-By") != "gatewaykit" {
		t.Errorf("got %d %v X-Served-By=%q", resp2.StatusCode, body, resp2.Header.Get("X-Served-By"))
	}
}
