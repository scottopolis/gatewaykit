// Package proxy forwards a request to an upstream and streams the response
// back. It is the last stage of every route's pipeline (Envoy's "router
// filter"). Written by hand on net/http; no httputil.ReverseProxy.
package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
	"github.com/scottopolis/gatewaykit/internal/respond"
)

// Proxy forwards requests for one route.
type Proxy struct {
	routePath   string
	stripPrefix bool
	balancer    *balancer
	timeout     time.Duration
	transport   http.RoundTripper
	log         *slog.Logger
}

// New builds the proxy for a route. The transport is shared across routes so
// upstream connections are pooled and reused.
func New(route config.Route, transport http.RoundTripper, log *slog.Logger) *Proxy {
	return &Proxy{
		routePath:   route.Path,
		stripPrefix: route.StripPrefix,
		balancer:    newBalancer(route.Upstream),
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

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The timeout covers the wait for response headers, not the whole body,
	// so long-lived streams (SSE) are not cut off. Cancelling ctx aborts the
	// upstream request; once headers arrive the timer is stopped.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	timer := time.AfterFunc(p.timeout, cancel)

	target := p.balancer.pick()
	resp, err := p.transport.RoundTrip(p.outboundRequest(ctx, r, target))
	timedOut := !timer.Stop()
	var netErr net.Error

	switch {
	case r.Context().Err() != nil:
		// The client went away; there is nobody to answer.
		if resp != nil {
			resp.Body.Close()
		}
		return
	case timedOut || (errors.As(err, &netErr) && netErr.Timeout()):
		if resp != nil {
			resp.Body.Close()
		}
		respond.Error(w, http.StatusGatewayTimeout, "upstream_timeout",
			"timed out waiting for upstream response headers")
		return
	case err != nil:
		p.log.Warn("upstream unreachable", "route", p.routePath, "target", target.Host, "err", err)
		respond.Error(w, http.StatusBadGateway, "bad_gateway", "upstream is unreachable")
		return
	}
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_ = http.NewResponseController(w).Flush()
	if err := stream(w, resp.Body); err != nil && r.Context().Err() == nil {
		// Headers are already sent. Abort so the client cannot mistake a partial body for EOF.
		p.log.Warn("response stream interrupted", "route", p.routePath, "err", err)
		panic(http.ErrAbortHandler)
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

// stream copies the body to the client, flushing after every chunk so
// streamed responses (SSE) reach the client as they are produced.
func stream(w http.ResponseWriter, body io.Reader) error {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	for {
		n, err := body.Read(buf)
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
