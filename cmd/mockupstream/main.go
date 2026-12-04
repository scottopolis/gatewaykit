// Command mockupstream runs simple upstream services for trying the gateway
// by hand. Each port is a separate service that names itself in responses.
//
//	mockupstream -ports 3001,3002,3003,3004,3005,3006
//
// Endpoints (on every port, under any prefix):
//
//	/healthz          200 {"status":"ok"}
//	.../slow?ms=2000  waits, then echoes
//	.../flaky         503 on 2 of every 3 requests
//	.../status/503    responds with that status
//	.../sse           three server-sent events, 500ms apart
//	anything else     echoes method, path, query, headers, and body as JSON
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

func main() {
	ports := flag.String("ports", "3001,3002,3003,3004,3005,3006", "comma-separated ports to listen on")
	flag.Parse()

	list := strings.Split(*ports, ",")
	errc := make(chan error, len(list))
	for _, p := range list {
		p = strings.TrimSpace(p)
		go func() {
			log.Printf("mock upstream listening on :%s", p)
			errc <- http.ListenAndServe(":"+p, service("upstream-"+p))
		}()
	}
	log.Fatal(<-errc)
}

func service(name string) http.Handler {
	var calls atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream", name)
		w.Header().Set("Server", "mockupstream/1.0")
		w.Header().Set("X-Powered-By", "go")
		last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]

		switch {
		case r.URL.Path == "/healthz":
			writeJSON(w, 200, map[string]string{"status": "ok", "upstream": name})
		case last == "slow":
			ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
			if ms == 0 {
				ms = 2000
			}
			select {
			case <-time.After(time.Duration(ms) * time.Millisecond):
				echo(w, r, name)
			case <-r.Context().Done():
			}
		case last == "flaky":
			if calls.Add(1)%3 != 0 {
				writeJSON(w, 503, map[string]string{"error": "flaky failure", "upstream": name})
				return
			}
			echo(w, r, name)
		case strings.Contains(r.URL.Path, "/status/"):
			code, err := strconv.Atoi(last)
			if err != nil || code < 100 || code > 599 {
				code = 400
			}
			writeJSON(w, code, map[string]any{"status": code, "upstream": name})
		case last == "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 1; i <= 3; i++ {
				fmt.Fprintf(w, "data: {\"event\":%d,\"upstream\":%q}\n\n", i, name)
				w.(http.Flusher).Flush()
				time.Sleep(500 * time.Millisecond)
			}
		default:
			echo(w, r, name)
		}
	})
}

func echo(w http.ResponseWriter, r *http.Request, name string) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var parsed any
	if json.Unmarshal(body, &parsed) != nil {
		parsed = string(body)
	}
	writeJSON(w, 200, map[string]any{
		"upstream": name,
		"method":   r.Method,
		"path":     r.URL.Path,
		"query":    r.URL.RawQuery,
		"headers":  r.Header,
		"body":     parsed,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
