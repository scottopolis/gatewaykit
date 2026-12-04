// Command dashboard is a development tool: it runs the test suite and shows
// test status, feature completion, and the request pipeline in a browser.
// A feature's status comes only from its tests, matched by name prefix
// (TestAuth_..., TestRateLimit_...), never from a hand-edited checklist.
//
//	dashboard -addr :8090
package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

// Feature is one config feature and the pipeline stage it belongs to.
type Feature struct {
	Name       string   `json:"name"`
	Stage      string   `json:"stage"` // pipeline stage shown in the diagram
	Config     string   `json:"config"`
	Prefixes   []string `json:"-"`
	Status     string   `json:"status"` // not_started, passing, failing
	Passed     int      `json:"passed"`
	Failed     int      `json:"failed"`
	TestsTotal int      `json:"tests_total"`
}

// features is the build plan, in build order.
var features = []Feature{
	{Name: "Config loading & validation", Stage: "startup", Config: "whole file", Prefixes: []string{"TestConfig_", "FuzzConfig_"}},
	{Name: "Health endpoint", Stage: "health", Config: "GET /health", Prefixes: []string{"TestHealth_"}},
	{Name: "Routing, 404 & 405", Stage: "route", Config: "path, methods", Prefixes: []string{"TestRouting_", "FuzzRouting_", "TestGateway_"}},
	{Name: "Proxy, timeouts, strip_prefix, SSE", Stage: "proxy", Config: "upstream.url, timeout, strip_prefix", Prefixes: []string{"TestProxy_"}},
	{Name: "API key auth", Stage: "auth", Config: "auth", Prefixes: []string{"TestAuth_"}},
	{Name: "Rate limiting", Stage: "ratelimit", Config: "rate_limit, global_rate_limit", Prefixes: []string{"TestRateLimit_"}},
	{Name: "Load balancing", Stage: "balance", Config: "upstream.targets, balance", Prefixes: []string{"TestBalance_"}},
	{Name: "Retry with backoff", Stage: "retry", Config: "retry", Prefixes: []string{"TestRetry_"}},
	{Name: "Circuit breaker", Stage: "breaker", Config: "circuit_breaker", Prefixes: []string{"TestBreaker_"}},
	{Name: "Header transforms", Stage: "transform", Config: "request/response_transform.headers", Prefixes: []string{"TestHeaderTransform_"}},
	{Name: "Body transforms", Stage: "transform", Config: "request/response_transform.body", Prefixes: []string{"TestBodyTransform_"}},
	{Name: "Active health checks", Stage: "balance", Config: "health_check", Prefixes: []string{"TestHealthCheck_"}},
}

type Test struct {
	Package string  `json:"package"`
	Name    string  `json:"name"`
	Result  string  `json:"result"` // pass, fail, skip
	Elapsed float64 `json:"elapsed"`
	Output  string  `json:"output,omitempty"`
}

type Report struct {
	Running   bool      `json:"running"`
	StartedAt time.Time `json:"started_at"`
	Duration  string    `json:"duration"`
	BuildErr  string    `json:"build_error,omitempty"`
	Tests     []Test    `json:"tests"`
	Features  []Feature `json:"features"`
	Commits   []string  `json:"commits"`
}

type server struct {
	mu     sync.Mutex
	report Report
}

func main() {
	addr := flag.String("addr", ":8090", "listen address")
	flag.Parse()
	s := &server{}
	go s.run()

	http.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	http.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(s.report)
	})
	http.HandleFunc("POST /api/run", func(w http.ResponseWriter, r *http.Request) {
		go s.run()
		w.WriteHeader(http.StatusAccepted)
	})
	log.Printf("dashboard on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}

// run executes the suite once; a second call while running is ignored.
func (s *server) run() {
	s.mu.Lock()
	if s.report.Running {
		s.mu.Unlock()
		return
	}
	s.report.Running = true
	s.report.StartedAt = time.Now()
	s.mu.Unlock()

	start := time.Now()
	cmd := exec.Command("go", "test", "-race", "-count=1", "-json", "./...")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	tests := parseTestJSON(out)
	if err != nil {
		fmt.Fprintf(&stderr, "\ngo test: %v", err)
		// Failures sort first. If Go exited before reporting one, show the run itself as failed.
		if len(tests) == 0 || tests[0].Result != "fail" {
			tests = append(tests, Test{Name: "go test", Result: "fail"})
		}
	}

	report := Report{
		StartedAt: start,
		Duration:  time.Since(start).Round(100 * time.Millisecond).String(),
		BuildErr:  strings.TrimSpace(stderr.String()),
		Tests:     tests,
		Features:  scoreFeatures(tests),
		Commits:   gitLog(),
	}
	s.mu.Lock()
	s.report = report
	s.mu.Unlock()
}

// parseTestJSON reads `go test -json` events into one result per top-level
// test (subtests are folded into their parent).
func parseTestJSON(out []byte) []Test {
	type event struct {
		Action  string
		Package string
		Test    string
		Elapsed float64
		Output  string
	}
	byKey := map[string]*Test{}
	failedTest := map[string]bool{}
	var order []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil || strings.Contains(e.Test, "/") {
			continue
		}
		if e.Test == "" {
			// A failed test also fails its package; report it only once.
			if e.Action != "fail" || failedTest[e.Package] {
				continue
			}
			e.Test = "Package failed"
		} else if e.Action == "fail" {
			failedTest[e.Package] = true
		}
		key := e.Package + "." + e.Test
		t, ok := byKey[key]
		if !ok {
			short := e.Package[strings.LastIndex(e.Package, "/")+1:]
			t = &Test{Package: short, Name: e.Test}
			byKey[key] = t
			order = append(order, key)
		}
		switch e.Action {
		case "output":
			if len(t.Output) < 4000 {
				t.Output += e.Output
			}
		case "pass", "fail", "skip":
			t.Result, t.Elapsed = e.Action, e.Elapsed
		}
	}
	tests := make([]Test, 0, len(order))
	for _, k := range order {
		t := *byKey[k]
		if t.Result == "pass" {
			t.Output = "" // only failures need their output
		}
		tests = append(tests, t)
	}
	sort.SliceStable(tests, func(i, j int) bool { return tests[i].Result == "fail" && tests[j].Result != "fail" })
	return tests
}

func scoreFeatures(tests []Test) []Feature {
	out := make([]Feature, len(features))
	for i, f := range features {
		for _, t := range tests {
			for _, p := range f.Prefixes {
				if strings.HasPrefix(t.Name, p) {
					f.TestsTotal++
					switch t.Result {
					case "pass":
						f.Passed++
					case "fail":
						f.Failed++
					}
				}
			}
		}
		switch {
		case f.Failed > 0:
			f.Status = "failing"
		case f.Passed > 0:
			f.Status = "passing"
		default:
			f.Status = "not_started"
		}
		out[i] = f
	}
	return out
}

func gitLog() []string {
	out, err := exec.Command("git", "log", "--oneline", "-20").Output()
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}
