package proxy

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/scottopolis/gatewaykit/internal/testutil"
)

func TestBalance_TargetSequence(t *testing.T) {
	a := testutil.NewUpstream(t, "A")
	b := testutil.NewUpstream(t, "B")
	for strategy, want := range map[string]string{"round_robin": "ABABABAB", "weighted_round_robin": "AABAAABA"} {
		t.Run(strategy, func(t *testing.T) {
			route := fmt.Sprintf(`{path: /, methods: [GET], upstream: {balance: %s, targets: [{url: %q, weight: 3}, {url: %q, weight: 1}]}}`, strategy, a.URL, b.URL)
			gw := newProxy(t, route, "")
			got := ""
			for range len(want) {
				resp, err := http.Get(gw.URL)
				if err != nil {
					t.Fatal(err)
				}
				got += resp.Header.Get("X-Upstream")
				resp.Body.Close()
			}
			if got != want {
				t.Errorf("target sequence = %s, want %s", got, want)
			}
		})
	}
}
