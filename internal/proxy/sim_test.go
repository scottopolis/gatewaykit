package proxy

// Deterministic simulation of the per-attempt loop (retry, circuit breaker,
// in-flight slots) against a fake upstream.
//
// Everything runs on one goroutine, so a seed fully determines the run:
//   - the fake upstream picks each attempt's outcome from the seed
//     (refused, saved then dropped, timeout before/after saving, 503, ok);
//   - a fake clock moves only when the simulation moves it;
//   - concurrency is simulated by starting another client's request *inside*
//     an attempt that is still in flight, so requests overlap in an order
//     the seed picks, with no real goroutine scheduling involved.
//
// After every step it checks rules that must always hold. A failure prints
// its seed; replay it with:  go test ./internal/proxy -run TestSim -sim.seed=N

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
)

var (
	simSeeds = flag.Int("sim.seeds", 2000, "number of simulation seeds to run")
	simSeed  = flag.Int64("sim.seed", -1, "replay one simulation seed")
)

const simRoute = `routes:
  - path: /orders
    methods: [GET, POST]
    upstream: {url: "http://sim.invalid", timeout: 5s}
    retry: {attempts: 3, backoff: exponential, initial_delay: 1s, on: [503]}
    circuit_breaker: {threshold: 3, window: 10s, cooldown: 5s}
`

type sim struct {
	rng     *rand.Rand
	now     time.Time
	p       *Proxy
	log     []string       // what happened, printed on failure
	saves   map[string]int // request id -> times the upstream saved it
	methods map[string]string
	trials  int // attempts in flight that were admitted while half-open
	depth   int // how many requests are overlapping right now
	nextID  int
	errs    []string
}

func (s *sim) fail(format string, args ...any) {
	s.errs = append(s.errs, fmt.Sprintf(format, args...))
}

func (s *sim) advance(d time.Duration) {
	s.now = s.now.Add(d)
	s.log = append(s.log, fmt.Sprintf("  clock +%v", d))
}

// RoundTrip is the fake upstream.
func (s *sim) RoundTrip(r *http.Request) (*http.Response, error) {
	id := r.Header.Get("X-Sim-Req")
	b := s.p.breaker
	b.mu.Lock()
	state, until := b.state, b.until
	b.mu.Unlock()
	if state == open && s.now.Before(until) {
		s.fail("upstream called for %s while the breaker is open", id)
	}
	if state == halfOpen {
		s.trials++
		defer func() { s.trials-- }()
		if s.trials > 1 {
			s.fail("%d trial requests in flight while half-open", s.trials)
		}
	}

	// While this attempt is in flight, maybe another client arrives.
	if s.depth < 3 && s.rng.IntN(4) == 0 {
		s.clientRequest()
	}

	outcome := []string{"refused", "saved-then-dropped", "timeout-before", "timeout-after", "503", "ok"}[s.rng.IntN(6)]
	s.log = append(s.log, fmt.Sprintf("  %s attempt -> %s", id, outcome))
	switch outcome {
	case "refused":
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	case "saved-then-dropped":
		s.saves[id]++
		return nil, io.ErrUnexpectedEOF
	case "timeout-before":
		return nil, simTimeout{}
	case "timeout-after":
		s.saves[id]++
		return nil, simTimeout{}
	case "503":
		return simResponse(503), nil
	default:
		s.saves[id]++
		return simResponse(200), nil
	}
}

type simTimeout struct{}

func (simTimeout) Error() string   { return "simulated timeout" }
func (simTimeout) Timeout() bool   { return true }
func (simTimeout) Temporary() bool { return true }

var _ net.Error = simTimeout{}

func simResponse(code int) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}
}

// clientRequest sends one client request through the proxy and checks the
// response.
func (s *sim) clientRequest() {
	s.depth++
	defer func() { s.depth-- }()
	s.nextID++
	id := fmt.Sprintf("req%d", s.nextID)
	method := []string{"GET", "POST"}[s.rng.IntN(2)]
	s.methods[id] = method
	s.log = append(s.log, fmt.Sprintf("%s %s starts", id, method))

	req := httptest.NewRequest(method, "/orders", strings.NewReader("{}"))
	req.Header.Set("X-Sim-Req", id)
	w := httptest.NewRecorder()
	s.p.ServeHTTP(w, req)

	s.log = append(s.log, fmt.Sprintf("%s -> %d", id, w.Code))
	switch w.Code {
	case 200, 502, 503, 504:
	default:
		s.fail("%s got unexpected status %d", id, w.Code)
	}
	if method == "POST" && s.saves[id] > 1 {
		s.fail("%s: POST saved %d times by the upstream", id, s.saves[id])
	}
}

func runSim(seed int64) *sim {
	cfg, err := config.Parse([]byte(simRoute))
	if err != nil {
		panic(err)
	}
	s := &sim{
		rng:     rand.New(rand.NewPCG(uint64(seed), 0)),
		now:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		saves:   map[string]int{},
		methods: map[string]string{},
	}
	s.p = New(cfg.Routes[0], s, slog.New(slog.DiscardHandler), func() time.Time { return s.now })
	s.p.wait = func(_ context.Context, d time.Duration) bool { s.advance(d); return true }
	for step := 0; step < 30 && len(s.errs) == 0; step++ {
		if s.rng.IntN(3) == 0 {
			s.advance(time.Duration(s.rng.IntN(8)) * time.Second)
		}
		s.clientRequest()
	}
	if n := len(s.p.slots); n != 0 && len(s.errs) == 0 {
		s.fail("%d in-flight slots still taken after every request finished", n)
	}
	return s
}

func TestSim_RetryBreakerAndSlots(t *testing.T) {
	seeds := []int64{}
	if *simSeed >= 0 {
		seeds = append(seeds, *simSeed)
	} else {
		for i := 0; i < *simSeeds; i++ {
			seeds = append(seeds, int64(i))
		}
	}
	for _, seed := range seeds {
		if s := runSim(seed); len(s.errs) > 0 {
			t.Fatalf("seed %d: %s\nreplay: go test ./internal/proxy -run TestSim -sim.seed=%d\nlast steps:\n%s",
				seed, strings.Join(s.errs, "; "), seed, strings.Join(tail(s.log, 25), "\n"))
		}
	}
}

func tail(lines []string, n int) []string {
	if len(lines) > n {
		return lines[len(lines)-n:]
	}
	return lines
}
