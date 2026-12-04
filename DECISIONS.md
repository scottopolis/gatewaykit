# DECISIONS

A running log of how GatewayKit was planned and built, and why. Written as we go,
not after the fact.

## Language: Go

- The standard library has a production-grade HTTP server (`net/http`) and client,
  goroutines for concurrent connections, `sync` for shared state, and a race
  detector (`go test -race`) that checks our concurrency claims on every test run.
- One static binary, no runtime to install.
- Dependencies: only `gopkg.in/yaml.v3`. No proxy or gateway libraries, and we do
  not use `httputil.ReverseProxy`; the forwarding logic is written by hand, as the
  brief requires.
- I am not a day-to-day Go developer, so the code stays deliberately plain: no
  generics tricks, no clever concurrency, comments where Go syntax is surprising.

## Research: what we borrowed from Envoy

Before designing, we read Envoy's HTTP filter and circuit-breaking docs to check
our assumptions against a real gateway.

- **Filter chain.** Envoy passes each request through an ordered list of filters;
  filters see the request in order and the response in reverse order, and the last
  filter (the router) forwards upstream. Go middleware
  (`func(http.Handler) http.Handler`) has the same "onion" shape, so the pipeline
  is a chain of middleware ending in the proxy.
- **Per-route chains.** Envoy lets each route have its own filter chain. GatewayKit
  builds each route's chain once at startup from only the features its config
  enables, so a route without `auth` has no auth code in its path.
- **Circuit breaking is a different thing in Envoy.** Envoy's circuit breakers cap
  concurrent connections and requests. Our config's breaker ("N failures within a
  window, then a cooldown") matches what Envoy calls *outlier detection*. We
  implement the config's semantics and note the difference.
- **Retry storms.** Envoy warns that retries multiply load on a struggling service.
  Our `attempts` cap bounds this, and every attempt counts toward the circuit
  breaker, so retries cannot keep hammering a dead upstream.

## Architecture

```text
cmd/gateway         main: load config, start server, graceful shutdown
cmd/mockupstream    mock upstream services: echo, slow, flaky, SSE, healthz
cmd/dashboard       dev dashboard: live test status and feature completion
internal/config     parse YAML, validate, apply global defaults, parse durations
internal/gateway    /health, route matching, 404/405, builds each route's chain
internal/proxy      forwarding to upstreams (and later: balancing, retry, breaker)
internal/testutil   scriptable fake upstream used by the tests
```

Request flow:

```text
/health -> match route (404) -> method check (405) -> auth -> rate limit -> request transform
        -> retry loop { breaker check -> pick target -> forward with timeout }
        <- response transform (on the way back)
```

Principles:

- **Config is validated once, at startup.** Unknown fields, bad durations,
  unknown strategies, and routes without upstreams stop the gateway with every
  error listed. Defaults (global timeout, global rate limit) are applied during
  loading, so the rest of the code never checks for "missing".
- **Adding a feature = adding one stage.** A stage is a middleware built from its
  config block. The route builder appends it only when configured.
- **One error format.** Every gateway-generated error is JSON:
  `{"error": "<code>", "message": "..."}`. Upstream unreachable is 502, upstream
  timeout is 504.
- **No global state.** `gateway.New(cfg)` returns an `http.Handler`, so tests can
  build any number of gateways from any config in one process.

## Prioritization

Build order, and why:

1. **Foundation**: config loading and validation, `/health`, routing, 404/405,
   forwarding, mock upstream, test harness. Everything else depends on it, and it
   is the brief's non-negotiable baseline.
2. **Auth (`api_key`)**: the highest-stakes feature. A bug here leaks data;
   a bug in most other features degrades service. Quick once the chain exists.
3. **Rate limiting**: applies to every route through the global default, and the
   brief asks directly about 50 concurrent requests on a limited route.
4. **Timeouts, `strip_prefix`, load balancing**: cheap, and used by most routes.
5. **Retry and circuit breaker**: the resilience story.
6. **Transforms**: headers first (cheap), then body mapping and envelope.
7. **Active health checks**: last; they need background goroutines and only
   matter for multi-target routes.

## Decisions on ambiguities in the config

The brief says ambiguities are intentional. Our calls:

- **Route matching** is by path prefix on a segment boundary: `/api/users`
  matches `/api/users` and `/api/users/1`, not `/api/usersx`. Longest prefix
  wins. Matching is case-sensitive.
- **Non-canonical paths are rejected with 400** (`..`, `.`, `//`, encoded `/`).
  Otherwise `/api/users/../internal` could be matched against one route's
  policies and resolved by the upstream as another path.
- **`/health` always wins**, even over a catch-all `/` route.
- **Auth runs before rate limiting**, so unauthenticated requests are rejected
  without consuming a real client's quota. Missing key: 401. Wrong key: 403.
  Keys are compared in constant time, and the key header is removed before
  forwarding so secrets never reach upstreams. An unknown `auth.type` fails at
  startup rather than letting traffic through.
- **Client IP** for `per: ip` comes from the TCP connection, not
  `X-Forwarded-For`, which clients can forge.
- **Timeouts cover the wait for response headers**, not the whole body.
  A total-time limit would cut every long-lived stream (SSE).
- **Retries on POST/PUT.** The example config retries `/api/orders`, which
  allows POST. We honor the config (it is an explicit operator choice), buffer the
  body so it can be resent, and flag the duplicate-write risk here.
- **Circuit breaker failures** are 5xx responses, timeouts, and connection
  errors. After the cooldown, one trial request is let through (half-open).
- **Body transforms** apply only to JSON bodies; anything else passes through
  unchanged. Streams (`text/event-stream`) are never buffered or transformed.
- **`$request_time` / `$response_time`** are RFC 3339 timestamps (UTC).
- **Redirects** from upstreams are passed to the client, not followed.

## Streaming: SSE yes, WebSockets deferred

- **SSE works by design**: responses are streamed and flushed rather than
  buffered, and timeouts apply only until headers arrive.
- **WebSockets are deferred.** They are not in the config schema. Supporting
  them means keeping the `Upgrade`/`Connection` headers for upgrade requests,
  hijacking the client connection, and copying bytes both ways (~50 lines). Auth
  and rate limiting would apply once, at upgrade time.

## Testing strategy: tests are how we validate the work

Test-driven: each feature lands with its tests in the same commit.

- **Design for testing.** `gateway.New(cfg)` takes options such as an injectable
  clock, so window, cooldown, and backoff tests advance time instead of sleeping.
- **Fake upstream** (`internal/testutil`): an `httptest.Server` that each test
  scripts ("503, 503, then 200", "hang for 2s") and that records every request it
  received, so tests assert what the upstream actually saw.
- **Layers**, all run by `make test` (`go test -race ./...`):
  1. Unit tests for core logic, table-driven, with expected values worked out by
     hand rather than copied from the implementation.
  2. Integration tests over real HTTP: gateway plus fake upstreams.
  3. Config tests against the provided `gateway.yaml` and a second config with
     different routes and values, because that is how the gateway will be graded.
  4. Concurrency tests (e.g. 50 parallel requests at a limit of 10 must allow
     exactly 10), always under the race detector.
  5. Fuzz tests (Go's built-in fuzzing) for config parsing, path matching, and
     body mapping: the gateway must never panic.
- **Test names map to features** (`TestAuth_...`, `TestRateLimit_...`), which the
  dashboard uses to show each feature's real status.
- **Adversarial agent.** Once auth and rate limiting land, a separate AI agent
  attacks the running gateway as a black box against written invariants: auth
  cannot be bypassed by path tricks, keys never reach upstreams, limits hold
  under concurrency, panics become 500s, slow or dead upstreams never hang the
  client, malformed config fails at startup. Every break becomes a regression
  test.

## How we used AI tools

Built with Amp (Claude). The workflow: read the brief together, ask the agent to
explain gateway concepts, check the plan against Envoy's docs, agree on
architecture and build order in conversation, then have the agent implement one
slice at a time with tests first. A dev dashboard (`cmd/dashboard`) shows test
status and feature completion so progress is checked against tests, not against
the agent's claims.

## Status

See README.md for the feature checklist. Partially implemented features and
what we would build next are listed here as the build progresses.
