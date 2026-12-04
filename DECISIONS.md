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
internal/gateway    /health, route matching, 404/405, access log, builds each route's chain
internal/auth       api_key middleware
internal/proxy      forwarding, load balancing, retry, circuit breaker, stall protection
internal/ratelimit  fixed and sliding window rate limiting
internal/transform  request and response header transforms
internal/respond    the one JSON error format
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
- **Two layers, one seam.** Policies that run once per client request (auth,
  rate limit, transforms) are outer middleware. Policies that run once per
  upstream *attempt* (retry, circuit breaker, target selection) live in a loop
  inside `proxy`, before any response byte is sent to the client. Making retry
  an outer middleware would force buffering every response to inspect its
  status, which breaks SSE and wastes memory. With the loop inside the proxy,
  retries never re-run auth or re-charge rate limits, each retry can pick the
  next target, every attempt feeds the breaker, and the winning response still
  streams straight through.
- **Never silently ignore config.** The config package parses the whole schema
  so any valid file loads. A block the gateway does not act on yet logs
  `feature configured but not implemented` at startup. A *security* block
  (auth) that is not implemented stops startup instead: fail closed.
- **One access-log line per request** (JSON: method, path, route, client IP,
  status, outcome, duration) plus an `X-Request-ID` sent to both client and
  upstream. Header values are never logged, so keys cannot leak into logs.
- **Once the response has started, errors abort the connection.** A panic or a
  broken upstream body after headers are sent drops the connection rather than
  appending error JSON or ending early, so a client never mistakes a partial
  response for a complete one.

### Adding a feature in an afternoon

Example: CORS.

1. Add the struct and its validation to `internal/config` (validation errors
   are collected, so one `v.add(...)` per rule).
2. Write `internal/cors` with a function returning
   `func(http.Handler) http.Handler`.
3. Append it in `gateway.buildPipeline` where it belongs in the order, and
   remove it from `notImplemented`.
4. Add an integration test using `testutil.Upstream`, which records exactly
   what the upstream received.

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
- **Timeouts** limit the wait for headers and each wait for upstream body
  bytes, not the total response duration. A stalled body aborts the connection
  rather than returning a clean partial response. SSE has no body-idle deadline:
  an idle subscription stays connected until the client disconnects or upstream ends.
- **In-flight requests** are limited to 512 per route, including uploads,
  backoff and streams. A full route rejects new requests with 503 instead of
  queuing more work. A retry keeps its original slot.
- **Retries** count total attempts, picking another target after a fixed or
  doubling delay. Only retry-enabled routes buffer request bodies (10 MiB max).
  GET, HEAD, PUT, DELETE and OPTIONS can replay on configured statuses, timeout
  or connection failure. POST and PATCH replay only on a non-timeout dial error:
  a dropped connection after a write does not prove the upstream rolled it back.
- **Circuit breaker failures** are 5xx responses, timeouts, and connection
  errors. Each upstream attempt counts against its route's rolling window;
  successes do not erase recent failures. Open routes report cooldown seconds
  rounded up. At expiry exactly one trial runs (other callers see zero seconds
  remaining). A failed trial restarts cooldown; an abandoned trial can be replaced.
- **Body transforms** apply only to JSON bodies; anything else passes through
  unchanged. Streams (`text/event-stream`) are never buffered or transformed.
- **`$request_time` / `$response_time`** are RFC 3339 timestamps (UTC).
- **Header transforms remove, then add**, so a header listed in both ends up
  with the configured value, never the client's. Response headers are changed
  at the moment they are sent, so nothing is buffered and SSE still streams,
  and the gateway's own 502/504 responses get them too. Body transforms are
  not implemented; they would need buffering (bounded, JSON only, skipping
  streams) and are logged as a startup warning when configured.
- **Redirects** from upstreams are passed to the client, not followed.
- **Balancing** starts in config order. Plain round robin ignores weights;
  smooth weighted round robin breaks ties in config order, so weights 3:1
  select A,A,B,A rather than serving all three A turns together.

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
- **Adversarial agent.** After auth and rate limiting landed, a separate AI agent
  attacks the running gateway as a black box against written invariants: auth
  cannot be bypassed by path tricks, keys never reach upstreams, limits hold
  under concurrency, panics become 500s, slow or dead upstreams never hang the
  client, malformed config fails at startup. Every break becomes a regression
  test.

## Rate limiting

- **One limiter per route**, state behind one mutex. With a limit of 10, 50
  simultaneous requests let exactly 10 through (tested under `-race`; removing
  the mutex lets 13 through and trips the race detector).
- **Sliding window is a log of timestamps**, not the two-bucket approximation.
  It is exact and easy to explain, and memory is bounded: at most `requests`
  timestamps per client, because rejected requests are not recorded.
- **Idle clients are swept** at most once per window, so IP churn cannot grow
  memory without bound. A client idle for a whole window has nothing left to
  count, so forgetting it is exact.
- **429 with `Retry-After`** (seconds until a request would be allowed).
- **The global default is copied per route**: each route gets its own quota,
  rather than all routes sharing one bucket.
- **Known limit:** per-IP uses the TCP peer. Behind a load balancer every
  client shares the balancer's IP. The fix is a trusted-proxy list, which is
  not in the schema; see "Production deployment" below.

## Response to the production-readiness review (GPT-6.2 Astra)

A third review asked what would block production. Status of each finding:

| Finding | Status |
| --- | --- |
| Configured auth does nothing | Fixed: auth implemented; an unimplemented security feature stops startup. Tests assert zero upstream requests without a valid key, and the key never reaches the upstream. |
| A public route can reach a protected backend resource | Mitigated: one decoding contract (decode once; reject `..`, `//`, encoded `/`, leftover `%`). New startup warning when a public route shares an upstream host with a protected one, since the gateway cannot know how the backend maps paths. |
| A stalled upstream holds capacity forever | Fixed: body-idle timeout (SSE exempt) and a per-route in-flight cap returning 503; slots are released on completion, timeout, or disconnect. |
| An incomplete response looks successful | Fixed: the connection is aborted once headers are sent. |
| Forged client identity | Fixed for `Forwarded`/`X-Forwarded-For`. Trusted-proxy support is deferred (not in the schema). |
| Retries can duplicate writes | Fixed: POST and PATCH are retried only when the request was never sent, never after a timeout or an error status, even though the example config lists POST on a retrying route. Tested with commit-then-disconnect. |

## Core-features review (GPT-6.2 Astra), at 509a843

Fixed, each with a test that fails without the fix:

- **A healthy SSE stream as the half-open trial kept the breaker half-open**
  for as long as the stream stayed open, so every other request got 503. The
  breaker now records success when a stream's headers arrive.
- **`retry.on: []` silently turned into the default `[502, 503, 504]`.** An
  explicit empty list now means "retry no statuses"; only an omitted list
  gets the default.
- **`auth.header` accepted invalid names and headers the gateway itself sets**
  (e.g. `X-Request-ID`, overwritten before auth, so no key could ever pass).
  Both are now config errors.

Known limits, not fixed in the time box:

- Go's pooled transport can itself resend a bodyless POST/PATCH that carries
  an `Idempotency-Key` header if a reused connection drops before the
  response. The fix is a dedicated non-reusing transport for writes.
- Retry buffering reads the request body before the upstream timer starts, so
  a client that stalls its upload holds a slot (bounded by the server's
  connection timeouts, not by a body deadline). The fix is a read deadline
  while buffering, returning 408.
- Hop-by-hop header cleanup runs after request transforms, so a transform
  that adds a hop-by-hop header (e.g. `Connection`) has it removed. Rejecting
  such names at config load would make this explicit.

## Black-box attack (subagent against the running binary)

A subagent attacked the real gateway with the example config: about 111 path,
encoding, absolute-form and header variants against auth; 50 concurrent
requests at a limit of 10; huge headers and bodies; 600 connections; bad
configs. Auth, rate limits, health, and config validation all held. It found:

- **Fixed: an API key sent to a public route reached that route's upstream.**
  Every route now strips the other routes' auth headers before forwarding.
- **Fixed: a client that declared a body and then stalled held the connection
  and an in-flight slot forever** (Go's server waits to drain the body before
  writing the response). Requests with a body now get a read deadline of the
  route timeout plus one second; the retry buffer returns 408 on expiry.
- **Known limit: a malformed chunked body returns 502** (blamed on the
  upstream) instead of 400. Telling client-body errors apart from upstream
  errors inside `RoundTrip` needs a wrapping reader; on a route with a breaker
  these could count as upstream failures.

## Review of the fixes (GPT-6.2 Astra), at 58f4670

- **Fixed (High): stripping other routes' auth headers broke routes that
  share a header name.** Two protected routes both using `X-API-Key` each
  deleted their own credential before auth ran, so every request got 401.
  A route now never strips its own auth header (compared case-insensitively).
- **Fixed (High): the upload deadline was cleared when upstream headers
  arrived,** but an upstream can answer before the upload ends. It now stays
  until the body reaches EOF, where Go's server resets it.
- **Known limits:** the upload deadline is a total cap (timeout + 1s), not an
  idle timer, so a slow-but-steady large upload on a retry route gets 408;
  requests rejected before the proxy (401, 404, 429, 503 overloaded) rely on
  the server's own drain limits for an unfinished body; after an SSE trial
  succeeds, a later stream failure is not counted by the breaker;
  `Content-Length` and `Expect` should also be reserved as auth header names.

## Production deployment

The listener serves plain HTTP. Before real API keys are sent, terminate TLS
at a trusted ingress, keep upstreams unreachable except through the gateway,
and replace the example keys.

## End-to-end proof against the real binary

Separate from the test suite, a parallel agent ran the built gateway with the
brief's `gateway.yaml`, the mock upstreams, and a second config with
different paths, ports, header names, and strategies. Each check judged both
what the client received and what the upstream actually saw: the mock's echo,
the gateway's access log, and a packet capture of gateway-to-upstream traffic.

As a control, the identical script ran against the foundation commit
(`3146c8d`, before auth, rate limiting, balancing, retry, and the breaker).

- **Main (`58f4670`): 22 of 22 checks passed. Foundation: 9 passed, 13 failed,**
  exactly the features it lacks. A harness that passed on both would prove
  nothing.
- Auth: on main, 401 without a key and 403 with a wrong key, and the upstream
  never receives the key, even when it is sent to a public route. On the
  foundation, a wrong key got 200 and the upstream received it.
- 50 concurrent requests at `/api/orders` with 9 requests left in the window:
  `{"200": 9, "429": 41}`, with 9 calls on the wire. The foundation let all 50
  through.
- The breaker: after 5 upstream failures, a healthy path got
  `503 {"error": "service_unavailable", "retry_after": 30}` with no upstream
  call. The foundation proxied it.
- Retry: the wire shows three `GET /api/orders/flaky` (503, 503, 200), and the
  client got 200 after 3.0s (1s + 2s backoff). The foundation made one call.
- Weighted balancing was A,A,B,A twice; SSE events arrived at 0.0s, 0.5s, and
  1.0s; a 1s timeout gave 504 at 1.002s; 83 responses had 83 access-log lines.

Not proven this way: body transforms and active health checks (not built),
and production behavior. Two later commits (`4bfe357`: shared auth headers and
the upload deadline) came after this run. They are covered by regression
tests and by running every README curl command against the real binary, not
by a rerun of this harness. The proof script needs root for packet capture
and fixed ports, so it is not committed as a `make` target.

## Bugs our own checks caught

- **Fuzzing found an auth-bypass precursor.** On its first run,
  `FuzzRouting_NeverPanics` found that `//` passed the canonical-path check
  (trimming the trailing slash turned it into `/`). Paths like `/api//internal`
  could then be matched one way here and resolved another way upstream. Fixed
  in the routing commit, before auth existed.
- **The independent review found real issues** (see below): a truncated
  upstream body looked complete to the client, `%252e%252e` survived our single
  decode, a second YAML document was silently ignored, `//` as a route path
  became a catch-all, and two tests would have passed with a wrong
  implementation. All were fixed with tests.
- **Mutation checks on auth.** After the auth tests passed, we broke the code on
  purpose (stop stripping the key; accept any key). Both mutations failed the
  suite, so the tests guard what they claim to.

## How we used AI tools

Built with Amp. The human made the product and priority calls; the agents wrote
code and checked each other.

- **Planning in conversation.** Read the brief together, had the agent explain
  gateway concepts, checked the plan against Envoy's docs, and agreed on
  architecture and build order before writing code.
- **One main agent on the critical path** (Claude Opus) built the features in
  order, each with tests in the same commit, because they all plug into the
  same pipeline and splitting them would cause conflicts.
- **Independent reviewers from other models at each milestone.** A different
  model is more likely to catch mistakes the author's model shares. The
  foundation got two reviews of `main`, both read-only:
  - **Gemini 4 Neon** reviewed it against the grading rubric. It drove the
    priorities: freeze the dashboard, put retry/breaker/balancing in a
    per-attempt loop inside the proxy rather than outer middleware, warn about
    configured-but-unimplemented features, add a structured access log, accept
    a `-config` flag, and document how to add a feature.
  - **Claude Fable** reviewed it as a skeptic, looking for bugs and security
    holes, and found the correctness issues listed under "Bugs our own checks
    caught".

  Later reviews ran on GPT-6.2 Astra: one asking what would block
  production, one on the core features, and one on the fixes themselves,
  which caught a regression the fixes introduced (see below). Each review
  went to an existing thread that already knew the code.
- **Parallel feature work.** While the main thread built rate limiting,
  header transforms, and the README, a parallel thread built the per-attempt
  loop in `internal/proxy` (balancing, retry, breaker, stall protection) as
  four commits. They were cherry-picked onto `main`, each commit checked out
  and tested on its own, with one conflict resolved in `gateway.go`.
- **A black-box attack subagent** ran the real binary and found an API key
  leaking to public routes and a stalled upload hanging forever. Both were
  fixed with regression tests.
- **Parallel fixes with file ownership.** The review's findings were split: a
  parallel thread (GPT-6.2 Astra) fixed `internal/config`, `internal/proxy`, and
  the dashboard, while the main thread built logging and auth in
  `internal/gateway` and `internal/auth`. No file was owned by both, so the
  parallel commit merged without conflicts; the main thread read its diff and
  reran the whole suite before pushing.
- **Tests as the source of truth.** A dev dashboard (`cmd/dashboard`) runs the
  suite and maps test-name prefixes to features, so progress is checked against
  tests, not the agent's claims. It is a dev aid and frozen; it is not part of
  the gateway.
- **Scope control.** Parallelism was used only to harden the core (reviews,
  fixes, attack testing), not to add features outside the brief.

## Status

Done, with tests: config loading and validation, `/health`, routing with
404/405/400, hand-written proxying (timeouts, `strip_prefix`, SSE), access
log, fail-closed startup, API key auth, rate limiting, header transforms,
load balancing, retry, circuit breaker, stall protection.

Not built: body transforms, active health checks.

Not implemented yet (logged as a warning at startup when configured): see the
list above. WebSockets are deferred (see Streaming).

## What we'd build next

1. **Active health checks**: one goroutine per multi-target route, stopped by a
   `Gateway.Close()`; the balancer skips targets marked unhealthy after
   `unhealthy_threshold` failures and restores them on the next success.
2. **Body transforms**: buffer only JSON request/response bodies, capped (413
   / 502 when over), never `text/event-stream`; strip `Accept-Encoding` on
   routes with a response body transform and recompute `Content-Length`.
3. **Trusted proxies**: accept `X-Forwarded-For` only from configured peers, so
   per-IP rate limits work behind a load balancer.
4. **Metrics** (request counts, latency, breaker state) next to the access log,
   and config hot-reload by building a new `Gateway` and swapping it atomically.
5. **WebSockets**: pass `Upgrade` through, hijack, and copy both ways.
