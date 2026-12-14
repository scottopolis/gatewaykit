#!/usr/bin/env bash
# Proves the simulation can catch bugs: plants one bug at a time in a
# throwaway copy of the repo and requires the simulation to FAIL on each.
# A harness that passes a planted bug is checking nothing.
set -uo pipefail
cd "$(dirname "$0")/.."
SEEDS=${SEEDS:-2000}
bad=0

plant() { # name, file, sed expression, package
	local name=$1 file=$2 expr=$3 pkg=$4 dir
	dir=$(mktemp -d)
	cp -r go.mod go.sum internal "$dir/"
	sed -i "$expr" "$dir/$file"
	if cmp -s "$file" "$dir/$file"; then
		echo "FAIL $name: the planted change did not apply (code moved?)"
		bad=1
	elif out=$(cd "$dir" && go test -count=1 "./$pkg" -run TestSim -sim.seeds="$SEEDS" 2>&1); then
		echo "FAIL $name: simulation passed with the bug planted"
		bad=1
	elif ! echo "$out" | grep -q 'seed [0-9]*:'; then
		echo "FAIL $name: test failed, but not by a simulation check:"
		echo "$out" | head -5 | sed 's/^/    /'
		bad=1
	else
		echo "PASS $name: caught ($(echo "$out" | grep -m1 -oE 'seed [0-9]+: [^;]{0,90}'))"
	fi
	rm -rf "$dir"
}

plant "retry POST after any error" internal/proxy/retry.go \
	's/return errors.As(err, \&op) \&\& op.Op == "dial" \&\& !op.Timeout()/_ = errors.As(err, \&op); return err != nil/' internal/proxy
plant "admit while half-open" internal/proxy/breaker.go \
	's/if b.state == closed || (b.state == open/if b.state != open || (b.state == open/' internal/proxy
plant "ignore an open breaker" internal/proxy/breaker.go \
	's/if b.state == closed || (b.state == open \&\& !now.Before(b.until))/if true/' internal/proxy
plant "leak an in-flight slot" internal/proxy/proxy.go \
	's/defer func() { <-p.slots }()/_ = 0/' internal/proxy
plant "rate limit off by one" internal/ratelimit/ratelimit.go \
	's/if len(b.times) >= l.limit {/if len(b.times) > l.limit {/' internal/ratelimit
plant "fixed window never resets" internal/ratelimit/ratelimit.go \
	's/b.windowStart, b.count = now, 0/b.windowStart = now/' internal/ratelimit

[ "$bad" -eq 0 ] && echo "all planted bugs caught"
exit "$bad"
