package proxy

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/testutil"
)

// newProxy serves a single route, described in YAML, in front of upstreamURL.
func newProxy(t *testing.T, routeYAML, upstreamURL string) *httptest.Server {
	t.Helper()
	yaml := "routes:\n  - " + strings.ReplaceAll(routeYAML, "$UPSTREAM", upstreamURL)
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg.Routes[0], NewTransport(), slog.New(slog.DiscardHandler), time.Now)
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv
}

func TestProxy_ForwardsRequestAndResponse(t *testing.T) {
	up := testutil.NewUpstream(t, "users")
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Header", "yes")
		w.Header().Set("Connection", "X-Secret-Hop")
		w.Header().Set("X-Secret-Hop", "must not reach client")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":7}`)
	})
	gw := newProxy(t, `{path: /api/users, methods: [POST], upstream: {url: "$UPSTREAM"}}`, up.URL)

	req, _ := http.NewRequest("POST", gw.URL+"/api/users/7?expand=1&x=%20y", strings.NewReader(`{"name":"ada"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Custom", "kept")
	req.Header.Set("X-Forwarded-For", "6.6.6.6") // forged by the client
	req.Header.Set("Forwarded", "for=6.6.6.6")
	req.Header.Set("Proxy-Authorization", "hop-by-hop secret")
	req.Header["User-Agent"] = []string{""} // client sends no User-Agent
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 201 || string(body) != `{"id":7}` || resp.Header.Get("X-Upstream-Header") != "yes" {
		t.Errorf("response = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp.Header.Get("X-Secret-Hop") != "" {
		t.Error("header named in upstream Connection must not reach the client")
	}

	got := up.Last(t)
	if got.Method != "POST" || got.Path != "/api/users/7" || got.RawQuery != "expand=1&x=%20y" {
		t.Errorf("upstream saw %s %s ? %s", got.Method, got.Path, got.RawQuery)
	}
	if string(got.Body) != `{"name":"ada"}` || got.Header.Get("Content-Type") != "application/json" {
		t.Errorf("upstream body/header = %q %v", got.Body, got.Header)
	}
	if got.Header.Get("X-Custom") != "kept" {
		t.Error("end-to-end headers must be forwarded")
	}
	if got.Header.Get("Proxy-Authorization") != "" {
		t.Error("hop-by-hop headers must not be forwarded")
	}
	if xff := got.Header.Get("X-Forwarded-For"); xff != "127.0.0.1" {
		t.Errorf("X-Forwarded-For = %q, want the real client IP only", xff)
	}
	if got.Header.Get("Forwarded") != "" {
		t.Error("client-supplied Forwarded reached upstream")
	}
	if got.Header.Get("User-Agent") != "" {
		t.Errorf("gateway must not invent a User-Agent, got %q", got.Header.Get("User-Agent"))
	}
}

func TestProxy_StripPrefix(t *testing.T) {
	cases := []struct {
		strip    bool
		target   string // path part of the upstream url
		in, want string
	}{
		{true, "", "/api/products/123", "/123"},
		{true, "", "/api/products", "/"},
		{true, "", "/api/products/a/b/", "/a/b/"},
		{false, "", "/api/products/123", "/api/products/123"},
		{true, "/v2", "/api/products/123", "/v2/123"},
		{false, "/base/", "/api/products", "/base/api/products"},
	}
	for _, tc := range cases {
		up := testutil.NewUpstream(t, "products")
		route := `{path: /api/products, methods: [GET], strip_prefix: ` +
			map[bool]string{true: "true", false: "false"}[tc.strip] +
			`, upstream: {url: "$UPSTREAM` + tc.target + `"}}`
		gw := newProxy(t, route, up.URL)
		resp, err := http.Get(gw.URL + tc.in)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := up.Last(t).Path; got != tc.want {
			t.Errorf("strip=%v target=%q: %s forwarded as %s, want %s", tc.strip, tc.target, tc.in, got, tc.want)
		}
	}
}

func TestProxy_RedirectsArePassedThroughNotFollowed(t *testing.T) {
	up := testutil.NewUpstream(t, "u")
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}}`, up.URL)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(gw.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/elsewhere" || len(up.Requests()) != 1 {
		t.Errorf("status=%d location=%q upstream calls=%d", resp.StatusCode, resp.Header.Get("Location"), len(up.Requests()))
	}
}

func TestProxy_UnreachableUpstreamIs502(t *testing.T) {
	up := testutil.NewUpstream(t, "dead")
	deadURL := up.URL
	up.Close() // nothing listens there any more
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}}`, deadURL)

	resp, err := http.Get(gw.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	assertGatewayError(t, resp, 502, "bad_gateway")
}

func TestProxy_SlowUpstreamIs504WithinTimeout(t *testing.T) {
	up := testutil.NewUpstream(t, "slow")
	release := make(chan struct{})
	defer close(release)
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done(): // the gateway gave up and closed the connection
		}
	})
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM", timeout: 100ms}}`, up.URL)

	start := time.Now()
	resp, err := http.Get(gw.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("took %v, timeout is 100ms", elapsed)
	}
	if got := up.Last(t).Path; got != "/x" {
		t.Errorf("upstream path = %q, want /x", got)
	}
	assertGatewayError(t, resp, 504, "upstream_timeout")
}

func TestProxy_TransportTimeoutIs504(t *testing.T) {
	up := testutil.NewUpstream(t, "slow headers")
	up.Handle(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}}`, up.URL)
	gw.Config.Handler.(*Proxy).transport.(*http.Transport).ResponseHeaderTimeout = 100 * time.Millisecond
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(gw.URL)
	if err != nil {
		t.Fatal(err)
	}
	assertGatewayError(t, resp, 504, "upstream_timeout")
}

func TestProxy_InterruptedBodyIsNotCleanEOF(t *testing.T) {
	up := testutil.NewUpstream(t, "interrupted")
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}}`, up.URL)
	resp, err := http.Get(gw.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if string(body) != "partial" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %q, %v; want partial body and unexpected EOF", body, err)
	}
}

// SSE: the timeout limits the wait for headers only, and each event must
// reach the client as soon as the upstream sends it.
func TestProxy_StreamsSSEPastTimeoutAndFlushesEachEvent(t *testing.T) {
	up := testutil.NewUpstream(t, "sse")
	next := make(chan struct{}, 1)
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		for i := 0; i < 3; i++ {
			select {
			case <-next:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, "data: event"+string(rune('0'+i))+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM", timeout: 100ms}}`, up.URL)

	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(gw.URL + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	time.Sleep(120 * time.Millisecond) // stream must survive the header timeout
	lines := bufio.NewScanner(resp.Body)
	for i := 0; i < 3; i++ {
		next <- struct{}{} // only release an event after headers / previous event arrive
		if !lines.Scan() {
			t.Fatalf("stream ended early at event %d: %v", i, lines.Err())
		}
		if want := "data: event" + string(rune('0'+i)); lines.Text() != want {
			t.Fatalf("got %q, want %q", lines.Text(), want)
		}
		lines.Scan() // blank line between events
	}
}

func assertGatewayError(t *testing.T, resp *http.Response, status int, code string) {
	t.Helper()
	defer resp.Body.Close()
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("status %d, body is not JSON: %v", resp.StatusCode, err)
	}
	if resp.StatusCode != status || body["error"] != code || body["message"] == "" {
		t.Errorf("got %d %v, want %d with error %q", resp.StatusCode, body, status, code)
	}
}

// Found by the attack subagent: a client that declares a body and then stalls
// must not hold the connection forever.
func TestProxy_StalledRequestBodyIsCutOffAtTheTimeout(t *testing.T) {
	for _, route := range []string{
		`{path: /, methods: [POST], upstream: {url: "$UPSTREAM", timeout: 200ms}}`, // cut off at 1.2s
		`{path: /, methods: [POST], upstream: {url: "$UPSTREAM", timeout: 200ms}, retry: {attempts: 2}}`,
	} {
		up := testutil.NewUpstream(t, "u")
		gw := newProxy(t, route, up.URL)
		conn, err := net.Dial("tcp", strings.TrimPrefix(gw.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(conn, "POST /x HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nab")
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		start := time.Now()
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		status := 0
		if err == nil {
			status = resp.StatusCode
			resp.Body.Close()
		}
		// The retry route buffers the body itself, so it must answer 408.
		if strings.Contains(route, "retry") && status != 408 {
			t.Errorf("retry route: status %d (err %v), want 408", status, err)
		}
		conn.Close()
		// Either an error response or a closed connection is fine; hanging is not.
		if time.Since(start) > 2500*time.Millisecond {
			t.Errorf("%s: stalled upload held the connection for %v", route, time.Since(start))
		}
	}
}
