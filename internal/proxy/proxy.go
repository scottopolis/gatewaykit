// Package proxy forwards a request to an upstream and streams the response
// back. It is the last stage of every route's pipeline (Envoy's "router
// filter"). Written by hand on net/http; no httputil.ReverseProxy.
package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/respond"
)

const maxInFlight = 512

// Proxy forwards requests for one route.
type Proxy struct {
	routePath   string
	stripPrefix bool
	balancer    *balancer
	breaker     *breaker
	slots       chan struct{}
	retry       *config.Retry
	wait        func(context.Context, time.Duration) bool
	timeout     time.Duration
	transport   http.RoundTripper
	log         *slog.Logger
}

// New builds the proxy for a route. The transport is shared across routes so
// upstream connections are pooled and reused.
func New(route config.Route, transport http.RoundTripper, log *slog.Logger, now func() time.Time) *Proxy {
	var b *breaker
	if route.CircuitBreaker != nil {
		b = &breaker{config: *route.CircuitBreaker, now: now}
	}
	return &Proxy{
		breaker:     b,
		slots:       make(chan struct{}, maxInFlight),
		routePath:   route.Path,
		stripPrefix: route.StripPrefix,
		balancer:    newBalancer(route.Upstream),
		retry:       route.Retry,
		wait:        waitForRetry,
		timeout:     route.Upstream.Timeout.Duration,
		transport:   transport,
		log:         log,
	}
}

// NewTransport returns the upstream HTTP transport. Compression is left alone
// so the client and upstream negotiate it end to end; the gateway never
// decompresses bodies it only passes through.
func NewTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true
	t.MaxIdleConnsPerHost = 100
	return t
}

// State is what this route's proxy is doing right now, for the admin page.
type State struct {
	Breaker         string // "closed", "open", "half_open", or "" if not configured
	CooldownSeconds int    // while the breaker is open
	InFlight        int
	InFlightLimit   int
}

// State reads the live counters. Safe to call while requests are in flight.
func (p *Proxy) State() State {
	breaker, cooldown := p.breaker.report()
	return State{
		Breaker:         breaker,
		CooldownSeconds: cooldown,
		InFlight:        len(p.slots),
		InFlightLimit:   cap(p.slots),
	}
}

// upstreamReporter is implemented by the gateway's access-log recorder. The
// proxy tells it which target it used, so the log and the admin page can show
// where a request went without the proxy knowing about either.
type upstreamReporter interface {
	SetUpstream(host string, attempt int)
}

// reportUpstream finds the recorder, which other ResponseWriters may wrap.
func reportUpstream(w http.ResponseWriter, host string, attempt int) {
	for {
		if r, ok := w.(upstreamReporter); ok {
			r.SetUpstream(host, attempt)
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		respond.Error(w, 503, "upstream_overloaded", "too many in-flight requests on this route")
		return
	}
	// Bound how long the client may take to send its body. Without this, a
	// client that sends a few bytes of a declared body and stops holds the
	// connection and an in-flight slot forever (found by the attack test).
	// Not cleared early: an upstream can answer before the upload finishes.
	// Once the body reaches EOF, Go's server resets the deadline itself, so
	// long responses and streams are not cut off.
	clientRead := http.NewResponseController(w)
	// Only for requests with a body: once a body is fully read, Go's server
	// watches the connection with the same deadline, so it gets one second of
	// margin to let the upstream header timeout (504) fire first.
	if r.ContentLength != 0 {
		_ = clientRead.SetReadDeadline(time.Now().Add(p.timeout + time.Second))
	}
	attempts := 1
	var delay time.Duration
	var replay []byte
	if p.retry != nil {
		attempts = p.retry.Attempts
		delay = p.retry.InitialDelay.Duration
	}
	for attempt := 0; attempt < attempts && r.Context().Err() == nil; attempt++ {
		epoch, allowed := p.breaker.admit(w)
		if !allowed {
			return
		}
		if attempt == 0 && p.retry != nil && r.ContentLength != 0 {
			var err error
			replay, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 10<<20))
			if err != nil {
				p.breaker.abandon(epoch)
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					respond.Error(w, 413, "payload_too_large", "retryable request body exceeds 10 MiB")
				} else if errors.Is(err, os.ErrDeadlineExceeded) {
					respond.Error(w, 408, "request_timeout", "request body was not received in time")
				} else {
					respond.Error(w, 400, "bad_request", "could not read request body")
				}
				return
			}
		}
		target := p.balancer.pick()
		reportUpstream(w, target.Host, attempt+1)
		ctx, cancel := context.WithCancel(r.Context())
		out := p.outboundRequest(ctx, r, target)
		if replay != nil {
			out.Body = io.NopCloser(bytes.NewReader(replay))
		}
		timer := time.AfterFunc(p.timeout, cancel)
		resp, err := p.transport.RoundTrip(out)
		if !timer.Stop() {
			err = context.DeadlineExceeded
		}
		if r.Context().Err() != nil {
			p.breaker.abandon(epoch)
			cancel()
			if resp != nil {
				resp.Body.Close()
			}
			return
		}
		failed := err != nil || (resp.StatusCode >= 500 && resp.StatusCode < 600)
		retrying := attempt+1 < attempts && shouldRetry(r.Method, p.retry.On, resp, err)
		breakerOpen := false
		if failed || retrying {
			breakerOpen = p.breaker.finish(epoch, failed)
		}
		if retrying {
			cancel()
			if resp != nil {
				resp.Body.Close()
			}
			if breakerOpen {
				continue
			}
			if !p.wait(r.Context(), delay) {
				return
			}
			if p.retry.Backoff == "exponential" {
				delay += min(delay, time.Duration(1<<63-1)-delay)
			}
			continue
		}
		defer cancel()
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				respond.Error(w, 504, "upstream_timeout", "timed out waiting for upstream response headers")
			} else {
				p.log.Warn("upstream unreachable", "route", p.routePath, "target", target.Host, "err", err)
				respond.Error(w, 502, "bad_gateway", "upstream is unreachable")
			}
			return
		}
		// A stream can stay open for hours, so its healthy headers are the
		// breaker's verdict; waiting for the stream to end would leave a
		// half-open breaker rejecting everyone else until then.
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		stream := mediaType == "text/event-stream"
		if !failed && stream {
			p.breaker.finish(epoch, false)
		}
		err = p.writeResponse(w, resp, cancel)
		if !failed && !stream {
			if r.Context().Err() != nil {
				p.breaker.abandon(epoch)
			} else {
				p.breaker.finish(epoch, err != nil)
			}
		}
		if err != nil && r.Context().Err() == nil {
			p.log.Warn("response stream interrupted", "route", p.routePath, "err", err)
			panic(http.ErrAbortHandler)
		}
		return
	}
}

// outboundRequest builds the request sent upstream: target URL, rewritten
// path, and headers with hop-by-hop fields removed.
func (p *Proxy) outboundRequest(ctx context.Context, r *http.Request, target *url.URL) *http.Request {
	u := *target
	u.Path = strings.TrimSuffix(target.Path, "/") + p.upstreamPath(r.URL.Path)
	u.RawPath = ""
	u.RawQuery = r.URL.RawQuery

	var body io.ReadCloser = http.NoBody
	if r.ContentLength != 0 {
		body = r.Body
	}
	out, _ := http.NewRequestWithContext(ctx, r.Method, u.String(), body)
	out.ContentLength = r.ContentLength

	out.Header = r.Header.Clone()
	removeHopByHop(out.Header)
	if _, ok := out.Header["User-Agent"]; !ok {
		out.Header.Set("User-Agent", "") // stop Go from adding its own
	}
	// The gateway is the edge: it replaces, rather than appends to, any
	// X-Forwarded-For the client sent, so upstreams see the real client IP.
	out.Header.Set("X-Forwarded-For", ClientIP(r))
	out.Header.Del("Forwarded")
	out.Header.Set("X-Forwarded-Host", r.Host)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	out.Header.Set("X-Forwarded-Proto", proto)
	return out
}

// upstreamPath applies strip_prefix: with route /api/products,
// /api/products/123 becomes /123 and /api/products becomes /.
func (p *Proxy) upstreamPath(path string) string {
	if !p.stripPrefix || p.routePath == "/" {
		return path
	}
	rest := strings.TrimPrefix(path, p.routePath)
	if rest == "" {
		return "/"
	}
	return rest
}

// ClientIP is the address of the TCP peer. X-Forwarded-For is ignored because
// clients can set it to anything.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// Hop-by-hop headers describe one connection, not the message, so a proxy
// must not forward them (RFC 9110 section 7.6.1).
var hopByHop = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func removeHopByHop(h http.Header) {
	// Connection can name more headers that are hop-by-hop for this message.
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range hopByHop {
		h.Del(name)
	}
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		dst[k] = append([]string(nil), vs...)
	}
	removeHopByHop(dst)
}

// Flush each chunk. Limit the wait for upstream bytes, not total stream time
// or time spent writing downstream. SSE can legitimately be silent indefinitely.
func (p *Proxy) writeResponse(w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc) error {
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	buf := make([]byte, 32*1024)
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var idle *time.Timer
	for {
		if mediaType != "text/event-stream" {
			if idle == nil {
				idle = time.AfterFunc(p.timeout, cancel)
			} else {
				idle.Reset(p.timeout)
			}
		}
		n, err := resp.Body.Read(buf)
		if idle != nil && !idle.Stop() {
			return context.DeadlineExceeded
		}
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			_ = rc.Flush()
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
