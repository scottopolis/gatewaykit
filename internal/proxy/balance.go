package proxy

import (
	"net/url"
	"sync"

	"github.com/scottopolis/gatewaykit/internal/config"
)

type balancer struct {
	mu      sync.Mutex
	targets []config.Target
	next    int
	scores  []int // only allocated for weighted round robin
}

func newBalancer(u config.Upstream) *balancer {
	b := &balancer{targets: u.Targets}
	if u.Balance == "weighted_round_robin" {
		b.scores = make([]int, len(u.Targets))
	}
	return b
}

func (b *balancer) pick() *url.URL {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.scores == nil {
		i := b.next
		b.next = (i + 1) % len(b.targets)
		return b.targets[i].Parsed
	}
	// Each target earns its weight; the winner spends the sum of all weights.
	best, total := 0, 0
	for i, t := range b.targets {
		b.scores[i] += t.Weight
		total += t.Weight
		if b.scores[i] > b.scores[best] {
			best = i
		}
	}
	b.scores[best] -= total
	return b.targets[best].Parsed
}
