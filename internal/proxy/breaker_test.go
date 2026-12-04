package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

func assertOpen(t *testing.T, resp *http.Response, seconds int) {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := fmt.Sprintf(`{"error": "service_unavailable", "retry_after": %d}`, seconds)
	if err != nil || resp.StatusCode != 503 || string(body) != want || resp.Header.Get("Retry-After") != strconv.Itoa(seconds) {
		t.Fatalf("status=%d Retry-After=%q body=%q err=%v", resp.StatusCode, resp.Header.Get("Retry-After"), body, err)
	}
}

func TestBreaker_CountsRetriesAndAdmitsOneTrial(t *testing.T) {
	up := testutil.NewUpstream(t, "u")
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	gw := newProxy(t, `{path: /, methods: [GET, POST], upstream: {url: "$UPSTREAM"}, retry: {attempts: 5}, circuit_breaker: {threshold: 2, window: 10s, cooldown: 3500ms}}`, up.URL)
	var ms atomic.Int64
	gw.Config.Handler.(*Proxy).breaker.now = func() time.Time { return time.UnixMilli(ms.Load()) }
	var waits atomic.Int64
	gw.Config.Handler.(*Proxy).wait = func(context.Context, time.Duration) bool { waits.Add(1); return true }
	assertOpen(t, request(t, "GET", gw.URL, ""), 4)
	if waits.Load() != 1 {
		t.Fatal("open breaker should skip backoff")
	}
	ms.Store(2501)
	assertOpen(t, request(t, "GET", gw.URL, ""), 1)
	if len(up.Requests()) != 2 {
		t.Fatal("did not stop after two failed attempts")
	}
	ms.Store(3500)
	// POST passes through the trial's actual 503 instead of retrying it.
	trial := request(t, "POST", gw.URL, "")
	if trial.StatusCode != 503 || trial.Header.Get("Retry-After") != "" {
		t.Fatal("missing failed trial")
	}
	assertOpen(t, request(t, "GET", gw.URL, ""), 4)
	ms.Store(7000)
	started, release := make(chan struct{}), make(chan struct{})
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	done := make(chan error, 1)
	go func() {
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(gw.URL)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				err = fmt.Errorf("trial returned %d", resp.StatusCode)
			}
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("trial did not start")
	}
	assertOpen(t, request(t, "GET", gw.URL, ""), 0)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	if resp := request(t, "POST", gw.URL, ""); resp.Header.Get("Retry-After") != "" {
		t.Fatal("success did not close breaker")
	}
	if resp := request(t, "POST", gw.URL, ""); resp.Header.Get("Retry-After") != "" {
		t.Fatal("failure history not reset")
	}
	assertOpen(t, request(t, "POST", gw.URL, ""), 4)
}

func TestBreaker_RollingWindow(t *testing.T) {
	up := testutil.NewUpstream(t, "u")
	var status atomic.Int64
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(int(status.Load())) })
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}, circuit_breaker: {threshold: 2, window: 5s, cooldown: 3s}}`, up.URL)
	var ms atomic.Int64
	gw.Config.Handler.(*Proxy).breaker.now = func() time.Time { return time.UnixMilli(ms.Load()) }
	for _, tc := range []struct{ ms, status int64 }{{0, 500}, {5000, 501}, {6000, 404}, {9999, 502}} {
		ms.Store(tc.ms)
		status.Store(tc.status)
		resp := request(t, "GET", gw.URL, "")
		if int64(resp.StatusCode) != tc.status {
			t.Fatalf("at %d got %d, want %d", tc.ms, resp.StatusCode, tc.status)
		}
	}
	assertOpen(t, request(t, "GET", gw.URL, ""), 3)
}

// Review finding: a healthy SSE stream as the half-open trial must close the
// breaker when its headers arrive, not when the stream ends.
func TestBreaker_HealthySSETrialClosesBreakerImmediately(t *testing.T) {
	up := testutil.NewUpstream(t, "u")
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}, circuit_breaker: {threshold: 1, window: 10s, cooldown: 5s}}`, up.URL)
	var ms atomic.Int64
	gw.Config.Handler.(*Proxy).breaker.now = func() time.Time { return time.UnixMilli(ms.Load()) }

	request(t, "GET", gw.URL, "").Body.Close() // one failure opens it
	assertOpen(t, request(t, "GET", gw.URL, ""), 5)

	ms.Store(5000) // cooldown over; the next request is the trial
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-r.Context().Done() // stays open until the client leaves
			return
		}
		io.WriteString(w, "ok")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", gw.URL+"/events", nil)
	stream, err := http.DefaultClient.Do(req)
	if err != nil || stream.StatusCode != 200 {
		t.Fatalf("trial stream: %v %v", stream, err)
	}
	defer stream.Body.Close()

	if resp := request(t, "GET", gw.URL+"/other", ""); resp.StatusCode != 200 {
		t.Fatalf("while the healthy trial stream is open, got %d; breaker should be closed", resp.StatusCode)
	}
}
