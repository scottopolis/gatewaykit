package gateway

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

func rlGateway(t *testing.T, rateLimit string, clock *fakeClock) (string, *testutil.Upstream) {
	t.Helper()
	up := testutil.NewUpstream(t, "up")
	gw := startGateway(t, `
routes:
  - path: /a
    methods: [GET]
    upstream: {url: "$up"}
    rate_limit: `+rateLimit+`
  - path: /b
    methods: [GET]
    upstream: {url: "$up"}
    rate_limit: `+rateLimit+`
`, clock, up)
	return gw.URL, up
}

func statusOf(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, _ := do(t, "GET", url)
	return resp.StatusCode, resp.Header.Get("Retry-After")
}

// The brief's question: 50 requests hit a rate-limited route at once.
func TestRateLimit_FiftyConcurrentRequestsAllowExactlyTheLimit(t *testing.T) {
	for _, strategy := range []string{"fixed_window", "sliding_window"} {
		url, up := rlGateway(t, `{requests: 10, window: 60s, strategy: `+strategy+`, per: ip}`, newFakeClock())
		var ok, limited atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				resp, err := http.Get(url + "/a")
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				switch resp.StatusCode {
				case 200:
					ok.Add(1)
				case 429:
					limited.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if ok.Load() != 10 || limited.Load() != 40 || len(up.Requests()) != 10 {
			t.Errorf("%s: %d allowed, %d limited, upstream saw %d; want 10/40/10",
				strategy, ok.Load(), limited.Load(), len(up.Requests()))
		}
	}
}

func TestRateLimit_FixedWindowResetsAtWindowEnd(t *testing.T) {
	clock := newFakeClock()
	url, _ := rlGateway(t, `{requests: 2, window: 10s, strategy: fixed_window}`, clock)

	for i := 0; i < 2; i++ {
		if s, _ := statusOf(t, url+"/a"); s != 200 {
			t.Fatalf("request %d: %d", i, s)
		}
	}
	clock.Advance(3 * time.Second)
	resp, body := do(t, "GET", url+"/a")
	if resp.StatusCode != 429 || body["error"] != "rate_limited" || resp.Header.Get("Retry-After") != "7" {
		t.Errorf("got %d %v Retry-After=%q, want 429 rate_limited with 7 seconds left",
			resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	clock.Advance(7 * time.Second) // window ends exactly now
	if s, _ := statusOf(t, url+"/a"); s != 200 {
		t.Errorf("after the window: %d, want 200", s)
	}
}

// Fixed windows allow a burst across the boundary; sliding windows do not.
func TestRateLimit_SlidingWindowBlocksBoundaryBurst(t *testing.T) {
	clock := newFakeClock()
	url, _ := rlGateway(t, `{requests: 2, window: 10s, strategy: sliding_window}`, clock)

	statusOf(t, url+"/a") // t=0
	clock.Advance(9 * time.Second)
	statusOf(t, url+"/a") // t=9
	clock.Advance(2 * time.Second)
	// t=11: the t=0 request has left the window, the t=9 one has not.
	if s, _ := statusOf(t, url+"/a"); s != 200 {
		t.Fatalf("t=11: %d, want 200", s)
	}
	// Now t=9 and t=11 are in the window. A fixed window would have reset
	// at t=10 and allowed this one too.
	s, retry := statusOf(t, url+"/a")
	if s != 429 || retry != "8" {
		t.Errorf("t=11 second request: %d Retry-After=%q, want 429 with 8s (until t=19)", s, retry)
	}
	clock.Advance(8 * time.Second)
	if s, _ := statusOf(t, url+"/a"); s != 200 {
		t.Errorf("t=19: %d, want 200", s)
	}
}

func TestRateLimit_RoutesHaveSeparateQuotas(t *testing.T) {
	url, _ := rlGateway(t, `{requests: 1, window: 60s}`, newFakeClock())
	if s, _ := statusOf(t, url+"/a"); s != 200 {
		t.Fatal(s)
	}
	if s, _ := statusOf(t, url+"/a"); s != 429 {
		t.Errorf("second /a: %d, want 429", s)
	}
	if s, _ := statusOf(t, url+"/b"); s != 200 {
		t.Errorf("/b must have its own quota, got %d", s)
	}
}

func TestRateLimit_GlobalDefaultAppliesToRoutesWithoutTheirOwn(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	gw := startGateway(t, `
gateway:
  global_rate_limit: {requests: 1, window: 60s}
routes:
  - {path: /default, methods: [GET], upstream: {url: "$up"}}
  - {path: /own, methods: [GET], upstream: {url: "$up"}, rate_limit: {requests: 3, window: 60s}}
`, newFakeClock(), up)
	codes := func(path string, n int) []int {
		var out []int
		for i := 0; i < n; i++ {
			s, _ := statusOf(t, gw.URL+path)
			out = append(out, s)
		}
		return out
	}
	if got := codes("/default", 2); got[0] != 200 || got[1] != 429 {
		t.Errorf("/default = %v, want [200 429] from the global limit", got)
	}
	if got := codes("/own", 4); got[2] != 200 || got[3] != 429 {
		t.Errorf("/own = %v, want 3 allowed then 429", got)
	}
}

// Auth runs first, so requests without a key never use up the quota.
func TestRateLimit_UnauthenticatedRequestsDoNotConsumeQuota(t *testing.T) {
	up := testutil.NewUpstream(t, "up")
	gw := startGateway(t, `
routes:
  - path: /api
    methods: [GET]
    upstream: {url: "$up"}
    auth: {type: api_key, header: X-API-Key, keys: [k]}
    rate_limit: {requests: 1, window: 60s}
`, newFakeClock(), up)
	for i := 0; i < 5; i++ {
		if s, _ := statusOf(t, gw.URL+"/api"); s != 401 {
			t.Fatalf("no key: %d, want 401", s)
		}
	}
	req, _ := http.NewRequest("GET", gw.URL+"/api", nil)
	req.Header.Set("X-API-Key", "k")
	if resp, _ := doReq(t, req); resp.StatusCode != 200 {
		t.Errorf("first keyed request: %d, want 200", resp.StatusCode)
	}
}
