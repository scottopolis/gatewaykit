// Package testutil provides a scriptable fake upstream for tests.
package testutil

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Request is what the upstream received, recorded so tests can assert on
// exactly what the gateway forwarded.
type Request struct {
	Method   string
	Path     string
	RawQuery string
	Host     string
	Header   http.Header
	Body     []byte
}

// Upstream is an httptest.Server that records every request and answers with
// a handler the test can swap at any time. The default handler echoes the
// request as JSON with status 200.
type Upstream struct {
	*httptest.Server
	Name string

	mu       sync.Mutex
	requests []Request
	handler  http.HandlerFunc
}

func NewUpstream(t testing.TB, name string) *Upstream {
	u := &Upstream{Name: name}
	u.handler = u.echo
	u.Server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.Close)
	return u
}

// Handle replaces how the upstream responds.
func (u *Upstream) Handle(h http.HandlerFunc) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.handler = h
}

// Requests returns a copy of every request received so far.
func (u *Upstream) Requests() []Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]Request(nil), u.requests...)
}

// Last returns the most recent request, failing the test if there is none.
func (u *Upstream) Last(t testing.TB) Request {
	t.Helper()
	reqs := u.Requests()
	if len(reqs) == 0 {
		t.Fatalf("upstream %s received no requests", u.Name)
	}
	return reqs[len(reqs)-1]
}

func (u *Upstream) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.requests = append(u.requests, Request{
		Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
		Host: r.Host, Header: r.Header.Clone(), Body: body,
	})
	h := u.handler
	u.mu.Unlock()
	h(w, r)
}

func (u *Upstream) echo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Upstream", u.Name)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"upstream": u.Name, "method": r.Method, "path": r.URL.Path, "query": r.URL.RawQuery,
	})
}
