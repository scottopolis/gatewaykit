package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

func request(t *testing.T, method, url, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRetry_AttemptLimitBodyReplayAndDelays(t *testing.T) {
	for strategy, want := range map[string][]time.Duration{"fixed": {time.Second, time.Second, time.Second}, "exponential": {time.Second, 2 * time.Second, 4 * time.Second}} {
		t.Run(strategy, func(t *testing.T) {
			a := testutil.NewUpstream(t, "A")
			b := testutil.NewUpstream(t, "B")
			for _, up := range []*testutil.Upstream{a, b} {
				up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429); io.WriteString(w, up.Name) })
			}
			route := fmt.Sprintf(`{path: /, methods: [PUT], upstream: {targets: [{url: %q}, {url: %q}]}, retry: {attempts: 4, backoff: %s, initial_delay: 1s, on: [429]}}`, a.URL, b.URL, strategy)
			gw := newProxy(t, route, "")
			delays := make(chan time.Duration, 8)
			gw.Config.Handler.(*Proxy).wait = func(_ context.Context, d time.Duration) bool { delays <- d; return true }
			resp := request(t, "PUT", gw.URL, "replace me")
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != 429 || string(body) != "B" {
				t.Fatalf("response = %d %q %v", resp.StatusCode, body, err)
			}
			var got []time.Duration
			for len(delays) > 0 {
				got = append(got, <-delays)
			}
			if !slices.Equal(got, want) {
				t.Errorf("delays=%v, want %v", got, want)
			}
			for _, up := range []*testutil.Upstream{a, b} {
				reqs := up.Requests()
				if len(reqs) != 2 {
					t.Fatalf("%s got %d calls", up.Name, len(reqs))
				}
				for _, r := range reqs {
					if string(r.Body) != "replace me" {
						t.Errorf("replayed body=%q", r.Body)
					}
				}
			}
		})
	}
}

func TestRetry_CommitThenDisconnect(t *testing.T) {
	up := testutil.NewUpstream(t, "orders")
	up.Handle(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })
	gw := newProxy(t, `{path: /, methods: [POST], upstream: {url: "$UPSTREAM"}, retry: {attempts: 3}}`, up.URL)
	assertGatewayError(t, request(t, "POST", gw.URL, "new order"), 502, "bad_gateway")
	if calls := up.Requests(); len(calls) != 1 || string(calls[0].Body) != "new order" {
		t.Fatalf("committed orders: %v", calls)
	}
}

func TestRetry_WriteSafetyAndFailover(t *testing.T) {
	for _, tc := range []struct {
		method, failure string
		want            int
	}{{"POST", "dial", 200}, {"PATCH", "status", 503}, {"POST", "timeout", 504}, {"GET", "timeout", 200}, {"GET", "unlisted", 418}} {
		t.Run(tc.method+tc.failure, func(t *testing.T) {
			a := testutil.NewUpstream(t, "A")
			b := testutil.NewUpstream(t, "B")
			switch tc.failure {
			case "dial":
				a.Close()
			case "timeout":
				a.Handle(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
			case "status":
				a.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
			default:
				a.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(418) })
			}
			gw := newProxy(t, fmt.Sprintf(`{path: /, methods: [%s], upstream: {timeout: 120ms, targets: [{url: %q}, {url: %q}]}, retry: {attempts: 2}}`, tc.method, a.URL, b.URL), "")
			resp := request(t, tc.method, gw.URL, "payload")
			if resp.StatusCode != tc.want {
				t.Fatalf("status=%d want %d", resp.StatusCode, tc.want)
			}
			if tc.want == 200 {
				if string(b.Last(t).Body) != "payload" {
					t.Error("missing replay")
				}
			} else if len(b.Requests()) != 0 {
				t.Error("unexpected retry")
			}
		})
	}
}

func TestRetry_BodyCapOnlyOnRetryRoutes(t *testing.T) {
	up := testutil.NewUpstream(t, "u")
	large := strings.Repeat("a", (10<<20)+1)
	gw := newProxy(t, `{path: /, methods: [PUT], upstream: {url: "$UPSTREAM"}, retry: {attempts: 2}}`, up.URL)
	assertGatewayError(t, request(t, "PUT", gw.URL, large), 413, "payload_too_large")
	if len(up.Requests()) != 0 {
		t.Fatal("oversized replay reached upstream")
	}
	plain := newProxy(t, `{path: /, methods: [PUT], upstream: {url: "$UPSTREAM"}}`, up.URL)
	if request(t, "PUT", plain.URL, large).StatusCode != 200 || len(up.Last(t).Body) != len(large) {
		t.Error("plain route did not forward entire body")
	}
}

func TestRetry_DisconnectEndsBackoff(t *testing.T) {
	up := testutil.NewUpstream(t, "u")
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}, retry: {attempts: 2, initial_delay: 1h}}`, up.URL)
	entered, exited := make(chan struct{}), make(chan struct{})
	gw.Config.Handler.(*Proxy).wait = func(ctx context.Context, d time.Duration) bool {
		close(entered)
		defer close(exited)
		return waitForRetry(ctx, d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", gw.URL, nil)
	go func() {
		resp, _ := http.DefaultClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("never entered backoff")
	}
	cancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("disconnect left backoff running")
	}
	if len(up.Requests()) != 1 {
		t.Error("retried after cancellation")
	}
}
