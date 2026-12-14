# GatewayKit

A lightweight, config-driven API gateway in Go. It reads a YAML config and
routes, authenticates, rate-limits, transforms, retries, load-balances, and
circuit-breaks requests to upstream services. The forwarding is written by hand
on `net/http`; no reverse-proxy or gateway libraries are used.

Design decisions, trade-offs, review findings, and what's next are in
[DECISIONS.md](DECISIONS.md).

## Setup

Prerequisites:

- **Go 1.25 or newer** ([go.dev/dl](https://go.dev/dl/)). The only dependency is
  `gopkg.in/yaml.v3`, which Go downloads on first build.
- `make` (optional; every target is one `go` command, shown below).
- `curl` and `jq` for the demo commands.

```sh
git clone https://github.com/scottopolis/gatewaykit
cd gatewaykit
make build          # or: go build -o bin/ ./cmd/...
```

## Run

In one terminal, start the mock upstream services (ports 3001-3006, one per
service in `gateway.yaml`):

```sh
make mock           # or: ./bin/mockupstream -ports 3001,3002,3003,3004,3005,3006
```

In another, start the gateway on :8080:

```sh
make run            # or: ./bin/gateway gateway.yaml
```

Add `-admin 127.0.0.1:8081` to serve a live admin page on that address: the
routes the active config loaded, each one's pipeline, circuit breaker state and
in-flight count, per-route and per-target counters, and the last 50 requests.
Its buttons send demo bursts through the gateway so you can watch a rate limit,
a retry, and the breaker trip and recover. It is off unless the flag is given,
and it listens on its own address, so it never collides with a route.

The config path can be given three ways: `-config gateway.yaml`, a positional
`gateway.yaml`, or `GATEWAY_CONFIG=gateway.yaml`. An invalid config stops
startup with every problem listed. Configured features that are not
implemented are logged as warnings at startup. Each request gets one JSON
access-log line on stderr, and every response has an `X-Request-ID`.

Each mock service echoes back the method, path, query, headers, and body it
received, so the responses below show what the upstream actually saw. It also
serves `/healthz`, `.../slow?ms=N`, `.../flaky` (503, 503, then 200),
`.../status/<code>`, and `.../sse`.

## Try it

Restart the gateway between sections if you want clean rate-limit and breaker
state.

```sh
# Health, routing, methods
curl -s localhost:8080/health                       # 200 {"status":"healthy","uptime_seconds":N}
curl -s localhost:8080/nope                         # 404 {"error":"not_found",...}
curl -s -X POST localhost:8080/api/products/1       # 405, with "Allow: GET"

# Proxying and strip_prefix (the echo shows the path the upstream received)
curl -s 'localhost:8080/api/users/7?x=1' | jq '{upstream, path, query}'   # path /api/users/7
curl -s localhost:8080/api/products/123 | jq .path                        # "/123"

# Weighted round robin, 3:1 between :3003 and :3004
for i in $(seq 8); do curl -s localhost:8080/api/products/x | jq -r .upstream; done

# API key auth on /api/internal
curl -s localhost:8080/api/internal/x                                   # 401
curl -s -H 'X-API-Key: wrong' localhost:8080/api/internal/x             # 403
curl -s -H 'X-API-Key: sk_live_abc123' localhost:8080/api/internal/x | jq '.headers["X-Api-Key"]'   # null: key not forwarded

# Path tricks are rejected rather than routed
curl -s --path-as-is localhost:8080/api/users/../internal/x             # 400

# Header transforms on /api/legacy (request: added/removed; response: Server removed)
curl -s -i -H 'X-Debug: 1' localhost:8080/api/legacy/v1/data

# Retry: /flaky fails twice, the gateway retries with 1s then 2s backoff, client gets 200
curl -s -w ' %{http_code}\n' localhost:8080/api/orders/flaky

# Rate limit: /api/orders allows 10 per 10s per IP
for i in $(seq 12); do curl -s -o /dev/null -w '%{http_code} ' localhost:8080/api/orders; done; echo
curl -s -i localhost:8080/api/orders | grep -i retry-after

# Circuit breaker on /api/internal: 5 failures, then 503 without calling the upstream
for i in $(seq 5); do curl -s -o /dev/null -H 'X-API-Key: sk_live_abc123' localhost:8080/api/internal/status/503; done
curl -s -H 'X-API-Key: sk_live_abc123' localhost:8080/api/internal/ok   # {"error": "service_unavailable", "retry_after": 30}

# Streaming (SSE): events arrive one at a time
curl -sN localhost:8080/api/users/sse
```

To see 502, stop the mock upstreams. `curl localhost:8080/api/products/slow?ms=15000`
returns 504 after the route's 10s timeout.

## Test

```sh
make test           # go test -race -count=1 ./...
make fuzz           # runs the fuzz tests for 20s each
```

The suite is self-contained: tests start real HTTP servers in-process, with a
scriptable fake upstream (`internal/testutil`) that records exactly what it
received, and an injectable clock so window and cooldown tests run instantly.
They run against the example `gateway.yaml` and a second config with different
routes and values (`examples/alternate.yaml`). Everything runs under the race
detector, including 50 concurrent requests against a rate limit.

`make dashboard` starts a dev dashboard on :8090 that runs the suite and maps
test names to features. It is a development aid, not part of the gateway.

## Features

- [x] Config loading and validation (unknown fields rejected, all errors listed), defaults from `global_*`
- [x] `GET /health` with uptime, always available
- [x] Routing: longest prefix on segment boundaries, 404, 405 with `Allow`
- [x] Rejects ambiguous paths (`..`, `//`, encoded `/`, double encoding) with 400
- [x] Hand-written proxying with streaming (SSE), hop-by-hop header handling, `X-Forwarded-For`
- [x] `strip_prefix`
- [x] Upstream timeout (`global_timeout`, `upstream.timeout`): 504; unreachable upstream: 502
- [x] Auth: `api_key` (401 missing, 403 wrong, constant-time compare, key never forwarded)
- [x] Rate limiting: `fixed_window`, `sliding_window`, `per: ip | global`, 429 + `Retry-After`
- [x] Load balancing: `round_robin`, `weighted_round_robin` (smooth: 3:1 gives A,A,B,A)
- [x] Retry with `fixed` / `exponential` backoff (POST/PATCH only when the request was never sent)
- [x] Circuit breaker: 503 with `retry_after`, one trial request after the cooldown
- [x] Stall protection: body-idle timeout (SSE exempt), upload deadline, per-route in-flight cap
- [x] Header transforms (request and response), with `$request_time`, `$response_time`, `$route_path`
- [x] Live admin page (`-admin`): routes, breaker state, counters, recent requests
- [ ] Body transforms (`mapping`, `envelope`): parsed, logged as not implemented
- [ ] Active health checks (`health_check`): parsed, logged as not implemented

Unimplemented blocks never stop a valid config from loading. The exception is
auth: a security feature that is configured but not implemented stops startup
instead of serving the route unprotected.

## Layout

```text
cmd/gateway         entry point: config, server, graceful shutdown
cmd/mockupstream    mock upstream services for manual testing
cmd/dashboard       dev dashboard (test status, feature completion)
internal/config     parse, validate, apply defaults
internal/gateway    /health, routing, access log, per-route pipeline
internal/auth       api_key middleware
internal/ratelimit  rate limiting middleware
internal/transform  header transforms
internal/proxy      forwarding, load balancing, retry, circuit breaker
internal/metrics    live counters and the recent-request ring
internal/admin      the live admin page (-admin)
internal/respond    the JSON error format
internal/testutil   scriptable fake upstream for tests
```

## Formal checks

`make verify` (needs Java 21) checks the TLA+ models in `spec/`. The first one
proves the retry policy never makes the upstream perform a POST twice, and
shows that Go's own transport can still resend one (a known gap).

- `spec/` is written by a separate agent from the requirements, without reading
  the code, and is locked by `spec/LOCK`. Changing a spec without updating the
  lock fails the check, and CI rejects any commit that changes `spec/` and
  other files together.
- Each model must behave as `spec/EXPECTATIONS` says: the safe model must pass
  and explore enough states; a deliberately broken policy and two
  "this state is reachable" checks must fail. So a checker that catches
  nothing, or a model that was quietly made trivial, fails too.
- GitHub Actions runs the checks and the tests on every push, so the agent
  that wrote the code never reports its own result.

## Simulation

`make sim` runs 10,000 seeded simulations each of the retry loop, circuit
breaker, and rate limiter. A seed decides every upstream failure, clock jump,
and which client requests overlap, all on one goroutine, so a failing seed
replays exactly: `make sim SEED=1234`. After every step it checks that a POST
is never saved twice, the breaker never calls a closed-off upstream or lets two
trial requests through, no in-flight slot leaks, and the rate limiter matches
a simple reference model. `make sim-selfcheck` plants six known bugs and
requires the simulation to catch each one.
