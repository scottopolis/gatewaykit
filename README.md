# GatewayKit

A lightweight, config-driven API gateway in Go. It reads a YAML config and
routes, authenticates, rate-limits, and proxies requests to upstream services.
The forwarding is written by hand on `net/http`; no proxy libraries are used.

Design decisions, trade-offs, and what's next are in [DECISIONS.md](DECISIONS.md).

## Prerequisites

- Go 1.25 or newer. The only dependency is `gopkg.in/yaml.v3`, which `go` downloads.
- `make` (optional; each target is one `go` command).

## Run

```sh
make mock                          # mock upstreams on ports 3001-3006 (separate terminal)
make run                           # gateway on :8080 with gateway.yaml
```

The config path can be given three ways:

```sh
go run ./cmd/gateway -config gateway.yaml
go run ./cmd/gateway gateway.yaml
GATEWAY_CONFIG=gateway.yaml go run ./cmd/gateway
```

An invalid config stops startup with every problem listed. Configured features
that are not implemented yet are logged as warnings at startup. Each request
gets one JSON access-log line on stderr.

## Try it

```sh
curl -s localhost:8080/health                                          # 200 {"status":"healthy",...}
curl -s localhost:8080/api/users/1                                     # proxied to :3001
curl -s localhost:8080/api/products/123                                # strip_prefix: upstream sees /123
curl -s -X DELETE localhost:8080/api/users                             # 405, with an Allow header
curl -s localhost:8080/nope                                            # 404
curl -s localhost:8080/api/internal/x                                  # 401: no key
curl -s -H 'X-API-Key: wrong' localhost:8080/api/internal/x            # 403
curl -s -H 'X-API-Key: sk_live_abc123' localhost:8080/api/internal/x   # 200; upstream never sees the key
for i in $(seq 12); do curl -s -o /dev/null -w '%{http_code} ' localhost:8080/api/orders; done   # 10 x 200, then 429 429
```

To see 502, stop the mock upstreams. `GET /api/users/slow?ms=40000` shows the
504 path (the route's timeout is the global 30s).

## Test

```sh
make test      # go test -race -count=1 ./...   (the whole suite, self-contained)
make fuzz      # runs the fuzz tests briefly
```

Tests start real HTTP servers in-process: a scriptable fake upstream
(`internal/testutil`) records exactly what it received, and an injectable clock
makes window and cooldown tests run instantly. They run against the example
`gateway.yaml` and a second config with different routes (`examples/alternate.yaml`).

`make dashboard` starts a dev dashboard on :8090 that runs the suite and maps
test names to features. It is a development aid, not part of the gateway.

## Features

- [x] Config loading, validation (unknown fields rejected), defaults from `global_*`
- [x] `GET /health` with uptime, always available
- [x] Routing: longest prefix on segment boundaries, 404, 405 with `Allow`
- [x] Rejects ambiguous paths (`..`, `//`, encoded `/`, double encoding) with 400
- [x] Hand-written proxying with streaming (SSE works), hop-by-hop header handling, `X-Forwarded-For`
- [x] `strip_prefix`
- [x] Upstream timeout (`global_timeout`, `upstream.timeout`): 504; unreachable: 502
- [x] Auth: `api_key` (401 missing, 403 wrong, key stripped before forwarding)
- [x] Rate limiting: `fixed_window`, `sliding_window`, `per: ip | global`, 429 + `Retry-After`
- [x] Load balancing: `round_robin`, `weighted_round_robin` (smooth: 3:1 gives A,A,B,A)
- [x] Retry with fixed / exponential backoff (POST/PATCH only when the request was never sent)
- [x] Circuit breaker, 503 with `retry_after`, half-open trial after cooldown
- [x] Stall protection: body-idle timeout (SSE exempt) and a per-route in-flight cap (503)
- [x] Header transforms (request / response), with `$request_time`, `$response_time`, `$route_path`
- [ ] Body transforms (mapping, envelope)
- [ ] Active health checks

Unimplemented blocks are parsed and logged as warnings; they never stop a valid
config from loading. The one exception is auth: a security feature that is
configured but not implemented stops startup rather than serving unprotected.

## Layout

```text
cmd/gateway         entry point
cmd/mockupstream    mock upstream services for manual testing
cmd/dashboard       dev dashboard (test status, feature completion)
internal/config     parse, validate, apply defaults
internal/gateway    /health, routing, access log, per-route pipeline
internal/auth       api_key middleware
internal/ratelimit  rate limiting middleware
internal/transform  header transforms
internal/proxy      forwarding, load balancing, retry, circuit breaker
internal/respond    the JSON error format
internal/testutil   scriptable fake upstream for tests
```
