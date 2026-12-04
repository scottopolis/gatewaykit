#!/usr/bin/env bash
# Black-box conformance check: runs a built gateway binary against real mock
# upstreams and checks each behavior the brief specifies, by what the client
# received AND what the upstream actually saw (the mock echoes the request).
#
#   scripts/prove.sh [gateway-binary] [mockupstream-binary]
#
# Uses ports 8080, 3001-3006 (the brief's gateway.yaml) and 9090, 4001-4002
# (a second config with different routes and values). Needs curl and jq.
set -u
GW=${1:-bin/gateway}
MOCK=${2:-bin/mockupstream}
OUT=$(mktemp -d)
PASS=0 FAIL=0

check() { # name, expected, actual
	if [ "$2" = "$3" ]; then PASS=$((PASS + 1)); printf 'PASS  %s\n' "$1"
	else FAIL=$((FAIL + 1)); printf 'FAIL  %s\n      expected: %s\n      actual:   %s\n' "$1" "$2" "$3"; fi
}
# req METHOD URL [curl args...]: prints status; headers in $OUT/h, body in $OUT/b
req() { local m=$1 u=$2; shift 2; curl -s -m 20 -X "$m" -D "$OUT/h" -o "$OUT/b" -w '%{http_code}' "$@" "$u"; }
hdr() { grep -i "^$1:" "$OUT/h" | head -1 | cut -d' ' -f2- | tr -d '\r'; }
body() { jq -r "$1" "$OUT/b" 2>/dev/null; }
stop() { kill $(jobs -p) 2>/dev/null; wait 2>/dev/null; }
trap stop EXIT
wait_port() { for _ in $(seq 50); do curl -s -o /dev/null "localhost:$1/health" && return; sleep 0.1; done; }

"$MOCK" -ports 3001,3002,3003,3004,3005,3006,4001,4002 >"$OUT/mock.log" 2>&1 &
"$GW" gateway.yaml >"$OUT/gw.log" 2>&1 &
wait_port 8080

echo "== The brief's gateway.yaml =="
check "GET /health is 200 healthy with integer uptime" "200 healthy number" \
	"$(req GET localhost:8080/health) $(body .status) $(body '.uptime_seconds|type')"
check "unmatched path is 404" 404 "$(req GET localhost:8080/nope)"
check "POST on GET-only /api/products is 405" 405 "$(req POST localhost:8080/api/products/1)"
check "basic proxy: /api/users/7?x=1 reaches :3001 with path and query intact" "200 upstream-3001 /api/users/7 x=1" \
	"$(req GET 'localhost:8080/api/users/7?x=1') $(body .upstream) $(body .path) $(body .query)"
check "strip_prefix: /api/products/123 reaches upstream as /123" "/123" "$(req GET localhost:8080/api/products/123 >/dev/null; body .path)"

seq_=""; for _ in $(seq 8); do req GET localhost:8080/api/products/x >/dev/null; seq_="$seq_$(body .upstream | sed 's/upstream-//') "; done
check "weighted_round_robin 3:1 over 8 requests" "3003 3003 3004 3003 3003 3003 3004 3003 " "$seq_"

check "auth: no key is 401" 401 "$(req GET localhost:8080/api/internal/x)"
check "auth: wrong key is 403" 403 "$(req GET localhost:8080/api/internal/x -H 'X-API-Key: sk_live_nope')"
check "auth: valid key is 200 and the upstream never sees the key" "200 upstream-3006 null" \
	"$(req GET localhost:8080/api/internal/x -H 'X-API-Key: sk_live_def456') $(body .upstream) $(body '.headers["X-Api-Key"]')"
check "auth: a key sent to a public route is not forwarded either" "null" \
	"$(req GET localhost:8080/api/users/1 -H 'X-API-Key: sk_live_abc123' >/dev/null; body '.headers["X-Api-Key"]')"
check "auth bypass: /api/users/../internal is rejected, not routed" 400 \
	"$(curl -s -o /dev/null -w '%{http_code}' --path-as-is localhost:8080/api/users/../internal/x)"

req GET localhost:8080/api/legacy/v1/data -H 'X-Debug: 1' -H 'X-Internal: 1' >/dev/null
check "request_transform headers: add X-Gateway, remove X-Debug/X-Internal" "gatewaykit null null" \
	"$(body '.headers["X-Gateway"][0]') $(body '.headers["X-Debug"]') $(body '.headers["X-Internal"]')"
check "request_transform: \$request_time is an RFC 3339 timestamp" "true" \
	"$(body '.headers["X-Request-Start"][0] | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T")')"
check "response_transform headers: Server/X-Powered-By removed, X-Served-By added" "|gatewaykit|" \
	"$(hdr Server)$(hdr X-Powered-By)|$(hdr X-Served-By)|"

check "retry: GET /api/orders/flaky (503, 503, 200 upstream) succeeds for the client" 200 "$(req GET localhost:8080/api/orders/flaky)"

codes=$(seq 50 | xargs -P 50 -I{} curl -s -o /dev/null -w '%{http_code}\n' localhost:8080/api/orders/burst | sort | uniq -c | awk '{printf "%s×%s ", $2, $1}')
check "rate limit: 50 concurrent at /api/orders (10 per 10s, 1 already used) let exactly 9 through" "200×9 429×41 " "$codes"
check "rate limit: 429 carries Retry-After" "true" "$(req GET localhost:8080/api/orders/x >/dev/null; [ -n "$(hdr Retry-After)" ] && echo true)"

for _ in 1 2 3 4 5; do req GET localhost:8080/api/internal/status/503 -H 'X-API-Key: sk_live_abc123' >/dev/null; done
check "circuit breaker: after 5 upstream failures, a healthy path gets the spec's 503 without reaching the upstream" \
	"503 service_unavailable number none" \
	"$(req GET localhost:8080/api/internal/ok -H 'X-API-Key: sk_live_abc123') $(body .error) $(body '.retry_after|type') $(hdr X-Upstream || true)$( [ -z "$(hdr X-Upstream)" ] && echo none)"

check "every request has one JSON access-log line" "true" \
	"$(n=$(grep -c '"msg":"request"' "$OUT/gw.log"); [ "$n" -ge 80 ] && echo true || echo "only $n lines")"
check "unimplemented features are announced at startup, not ignored" "true" \
	"$(grep -q '"feature":"health_check"' "$OUT/gw.log" && echo true)"
kill %2 2>/dev/null; wait %2 2>/dev/null

echo "== A different config: other paths, ports, header names, strategies =="
cat >"$OUT/alt.yaml" <<'EOF'
gateway: {port: 9090, global_timeout: "1s"}
routes:
  - path: /svc
    methods: [GET]
    strip_prefix: true
    upstream: {url: "http://127.0.0.1:4001"}
    auth: {type: api_key, header: Authorization-Key, keys: ["alt-key"]}
    rate_limit: {requests: 3, window: 30s, strategy: fixed_window, per: global}
  - path: /rr
    methods: [GET]
    upstream:
      targets: [{url: "http://127.0.0.1:4001"}, {url: "http://127.0.0.1:4002"}]
      balance: round_robin
EOF
"$GW" -config "$OUT/alt.yaml" >"$OUT/gw-alt.log" 2>&1 &
wait_port 9090
check "alt: custom auth header, no key is 401" 401 "$(req GET localhost:9090/svc/a)"
check "alt: valid key strips prefix and the key" "200 /a null" \
	"$(req GET localhost:9090/svc/a -H 'Authorization-Key: alt-key') $(body .path) $(body '.headers["Authorization-Key"]')"
check "alt: global limit of 3 (1 used) then 429" "200 200 429" \
	"$(for _ in 1 2 3; do printf '%s ' "$(req GET localhost:9090/svc/a -H 'Authorization-Key: alt-key')"; done | sed 's/ $//')"
seq_=""; for _ in 1 2 3 4; do req GET localhost:9090/rr/x >/dev/null; seq_="$seq_$(body .upstream | sed 's/upstream-//') "; done
check "alt: round_robin alternates" "4001 4002 4001 4002 " "$seq_"
start=$(date +%s.%N); code=$(req GET 'localhost:9090/rr/slow?ms=5000'); took=$(echo "$(date +%s.%N) - $start" | bc)
check "alt: 1s global_timeout gives 504 in about 1s for a 5s upstream" "504 true" "$code $(echo "$took < 2" | bc | sed 's/1/true/;s/0/false/')"

echo "== Malformed config =="
printf 'routes:\n  - {path: api, methods: [FETCH], upstream: {url: x}, auht: {}}\n' >"$OUT/bad.yaml"
"$GW" "$OUT/bad.yaml" >"$OUT/bad.log" 2>&1; ec=$?
check "malformed config exits non-zero and names the problem" "1 true" "$ec $(grep -q 'auht' "$OUT/bad.log" && echo true)"

echo "== $PASS passed, $FAIL failed  (logs: $OUT) =="
[ "$FAIL" -eq 0 ]
