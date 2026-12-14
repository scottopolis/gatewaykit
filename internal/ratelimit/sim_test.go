package ratelimit

// Deterministic simulation: many clients hit one limiter in a seeded order,
// with a fake clock jumping by seeded amounts. Each decision is compared with
// a simple reference model kept by the test.
//
// Replay a failing seed with:  go test ./internal/ratelimit -run TestSim -sim.seed=N

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/scottopolis/gatewaykit/internal/config"
)

var (
	simSeeds = flag.Int("sim.seeds", 2000, "number of simulation seeds to run")
	simSeed  = flag.Int64("sim.seed", -1, "replay one simulation seed")
)

func runLimiterSim(seed int64) error {
	rng := rand.New(rand.NewPCG(uint64(seed), 1))
	limit := 1 + rng.IntN(5)
	window := time.Duration(1+rng.IntN(10)) * time.Second
	strategy := []string{"fixed_window", "sliding_window"}[rng.IntN(2)]
	per := []string{"ip", "global"}[rng.IntN(2)]
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := New(config.RateLimit{Requests: limit, Window: config.Duration{Duration: window}, Strategy: strategy, Per: per},
		func() time.Time { return now })

	allowed := map[string][]time.Time{} // reference model: allowed request times per bucket
	for step := 0; step < 200; step++ {
		if rng.IntN(3) == 0 {
			now = now.Add(time.Duration(rng.IntN(int(window/time.Millisecond)+500)) * time.Millisecond)
		}
		client := fmt.Sprintf("10.0.0.%d", rng.IntN(4))
		key := client
		if per == "global" {
			key = ""
		}
		ok, retryAfter := l.Allow(key)

		// How many allowed requests fall in the last window, (now-window, now].
		inWindow := 0
		for _, t := range allowed[key] {
			if t.After(now.Add(-window)) {
				inWindow++
			}
		}
		where := fmt.Sprintf("%s limit=%d window=%v per=%s step=%d", strategy, limit, window, per, step)
		switch {
		case strategy == "sliding_window" && ok != (inWindow < limit):
			return fmt.Errorf("%s: allowed=%v but %d of %d used in the last window", where, ok, inWindow, limit)
		case strategy == "fixed_window" && ok && inWindow >= 2*limit:
			return fmt.Errorf("%s: allowed a request with %d already in the last window (max 2x limit across a boundary)", where, inWindow)
		case strategy == "fixed_window" && !ok && inWindow == 0:
			return fmt.Errorf("%s: rejected a client with no requests in the last window", where)
		case !ok && (retryAfter <= 0 || retryAfter > window):
			return fmt.Errorf("%s: Retry-After %v outside (0, %v]", where, retryAfter, window)
		}
		if ok {
			allowed[key] = append(allowed[key], now)
		}
	}
	return nil
}

func TestSim_RateLimiterMatchesReferenceModel(t *testing.T) {
	seeds := []int64{}
	if *simSeed >= 0 {
		seeds = append(seeds, *simSeed)
	} else {
		for i := 0; i < *simSeeds; i++ {
			seeds = append(seeds, int64(i))
		}
	}
	for _, seed := range seeds {
		if err := runLimiterSim(seed); err != nil {
			t.Fatalf("seed %d: %v\nreplay: go test ./internal/ratelimit -run TestSim -sim.seed=%d", seed, err, seed)
		}
	}
}
