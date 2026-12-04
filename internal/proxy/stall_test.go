package proxy

import (
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

func TestProxy_BodyIdleTimeoutAbortsAndReleasesSlot(t *testing.T) {
	up := testutil.NewUpstream(t, "stall")
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		// More than one timeout elapses in total, but data keeps arriving.
		for range 4 {
			io.WriteString(w, "tick")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		<-r.Context().Done()
	})
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM", timeout: 150ms}}`, up.URL)
	gw.Config.Handler.(*Proxy).slots = make(chan struct{}, 1)
	resp := request(t, "GET", gw.URL, "")
	body, err := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ticktickticktick" || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %d %q, %v; want full prefix then unexpected EOF", resp.StatusCode, body, err)
	}
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	for range 2 {
		if got := request(t, "GET", gw.URL, "").StatusCode; got != 204 {
			t.Fatalf("slot not released; got %d", got)
		}
	}
}

func TestProxy_OverloadRefusesWorkAndDisconnectFreesSlot(t *testing.T) {
	up := testutil.NewUpstream(t, "stream")
	ended := make(chan struct{})
	up.Handle(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(ended)
	})
	gw := newProxy(t, `{path: /, methods: [GET], upstream: {url: "$UPSTREAM"}}`, up.URL)
	gw.Config.Handler.(*Proxy).slots = make(chan struct{}, 1)
	stream := request(t, "GET", gw.URL, "")
	assertGatewayError(t, request(t, "GET", gw.URL, ""), 503, "upstream_overloaded")
	if len(up.Requests()) != 1 {
		t.Fatal("overloaded request reached upstream")
	}
	stream.Body.Close()
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("disconnect did not reach upstream")
	}
	up.Handle(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	deadline := time.Now().Add(time.Second)
	for {
		resp := request(t, "GET", gw.URL, "")
		resp.Body.Close()
		if resp.StatusCode == 204 {
			break
		}
		if resp.StatusCode != 503 || time.Now().After(deadline) {
			t.Fatalf("slot not released: %d", resp.StatusCode)
		}
		time.Sleep(time.Millisecond)
	}
}
