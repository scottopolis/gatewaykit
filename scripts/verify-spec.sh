#!/usr/bin/env bash
# Formal checks. Run by CI, not by the agent that wrote the code.
#
#   scripts/verify-spec.sh          check the spec lock, then run every model
#   scripts/verify-spec.sh lock     rewrite spec/LOCK (spec-only commits, human-approved)
#
# Every model in spec/EXPECTATIONS must behave exactly as listed:
#   - "pass" models must pass AND explore at least min_states states, so a
#     model that was quietly over-constrained fails instead of passing.
#   - "fail" models must fail on the named invariant. These are the broken
#     variant (proves the checker can catch a bug) and reachability witnesses
#     (prove the model really reaches retries and dropped connections).
set -euo pipefail
cd "$(dirname "$0")/.."

TLC_URL=https://github.com/tlaplus/tlaplus/releases/download/v1.8.0/tla2tools.jar
TLC_SHA=a44d1d017b5f3c3c3e55434793e4ab35e740d08f3da2327b4733a184f90ed8b6
JAR=.tools/tla2tools.jar

lock_contents() { (cd spec && find . -type f ! -name LOCK ! -path './states/*' ! -name '*_TTrace_*' | LC_ALL=C sort | xargs sha256sum); }

if [ "${1:-}" = lock ]; then
	lock_contents >spec/LOCK
	echo "wrote spec/LOCK"
	exit 0
fi

# 1. The spec must be exactly what was approved.
if ! diff <(lock_contents) spec/LOCK >/tmp/spec-lock.diff; then
	echo "FAIL spec/ does not match spec/LOCK (specs changed without approval):"
	cat /tmp/spec-lock.diff
	exit 1
fi
echo "PASS spec/LOCK matches"

# 2. Pinned checker.
if [ ! -f "$JAR" ] || ! echo "$TLC_SHA  $JAR" | sha256sum -c --quiet 2>/dev/null; then
	mkdir -p .tools && curl -sSL -o "$JAR" "$TLC_URL"
	echo "$TLC_SHA  $JAR" | sha256sum -c --quiet
fi

# 3. Every model behaves as expected.
failures=0
while read -r cfg expect invariant min_states; do
	case "$cfg" in '' | '#'*) continue ;; esac
	out=$(cd spec && java -XX:+UseParallelGC -cp "../$JAR" tlc2.TLC -workers auto -deadlock \
		-metadir /tmp/tlc-states -config "$cfg" RetryIdempotency.tla 2>&1) || true
	states=$(echo "$out" | grep -oE '[0-9]+ distinct states found' | tail -1 | grep -oE '^[0-9]+' || echo 0)
	violated=$(echo "$out" | grep -oE 'Invariant [A-Za-z0-9_]+ is violated' | awk '{print $2}' | head -1 || true)
	clean=$(echo "$out" | grep -q 'Model checking completed. No error has been found' && echo yes || echo no)
	if [ "$expect" = pass ] && [ "$clean" = yes ] && [ "$states" -ge "$min_states" ]; then
		echo "PASS $cfg: no violation, $states states (min $min_states)"
	elif [ "$expect" = fail ] && [ "$violated" = "$invariant" ]; then
		echo "PASS $cfg: $invariant violated, as expected"
	else
		echo "FAIL $cfg: expected $expect ${invariant}; got violated=${violated:-none} clean=$clean states=$states"
		echo "$out" | tail -20 | sed 's/^/    /'
		failures=$((failures + 1))
	fi
done <spec/EXPECTATIONS

[ "$failures" -eq 0 ] && echo "all formal checks passed" || { echo "$failures formal check(s) failed"; exit 1; }
