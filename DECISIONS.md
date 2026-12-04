# DECISIONS

How GatewayKit was planned and built in two hours, and why. Setup, the curl
demo, and the feature checklist are in [README.md](README.md).

## Summary

- **Built:** config validation, `/health`, routing (404/405), hand-written
  proxying with streaming, `strip_prefix`, timeouts, API key auth, rate
  limiting (fixed and sliding windows), header transforms, load balancing,
  retry with backoff, circuit breaker, and protection against stalled
  upstreams and clients, plus an optional live admin page.
- **Not built:** body transforms and active health checks. Both are parsed
  and logged as "configured but not implemented" at startup, never silently
  ignored.
- **Proof:** besides the test suite (`make test`), the real binary was checked
  end to end against the brief's config and a second config. It passed 22 of
  22 checks; the same script against an early commit failed the 13 checks for
  features that commit lacked.

## Why Go

The standard library has a production-grade HTTP server and client, and
`go test -race` checks every concurrency claim on every run. The only
dependency is a YAML parser. The code is deliberately plain: mutexes and small
structs, no clever tricks.

## How we prioritized

1. **The required baseline first:** config, `/health`, routing, 404/405,
   proxying. Everything else plugs into it.
2. **Auth next,** because a bug there leaks data; most other bugs only degrade
   service.
3. **Rate limiting,** because it applies to every route by default and the
   brief asks directly about 50 concurrent requests.
4. **Resilience:** load balancing, retry, circuit breaker.
5. **Header transforms,** which are small and need no buffering.
6. **Left out:** body transforms and active health checks, the costliest
   remaining features. A clean, tested core beats half-built extras.

## Architecture

One request flows through:

```text
/health → route match (404, 405) → auth → rate limit → transforms → proxy
                                                                     └ per attempt: breaker → pick target → forward
```

- **Config is checked once, at startup** ([internal/config](internal/config/config.go)).
  Unknown fields, bad values, and typos stop the gateway with every problem
  listed. Defaults are filled in there, so the rest of the code never checks
  for missing values.
- **Each route's pipeline is built once, from only the features it
  configures** ([buildPipeline](internal/gateway/gateway.go)), the same idea
  as Envoy's per-route filter chains.
- **Two layers.** Policies that run once per client request (auth, rate
  limit, transforms) are middleware. Policies that run once per upstream
  attempt (retry, breaker, target selection) live in a loop inside
  [the proxy](internal/proxy/proxy.go), before anything is sent to the client.
  So retries never re-run auth or use up rate-limit quota, and successful
  responses, including SSE, stream straight through without buffering.
- **Fail closed.** If a security feature were configured but not built, the
  gateway would refuse to start rather than serve the route unprotected.
- **One JSON error format and one access-log line per request**
  ([internal/respond](internal/respond/respond.go),
  [accesslog.go](internal/gateway/accesslog.go)). Header values are never
  logged, so keys can't leak into logs.

**Adding a feature** (for example CORS): add its config and validation in
`internal/config`, write a package returning a middleware, append it in
`buildPipeline`, and add a test using the fake upstream in
[internal/testutil](internal/testutil/upstream.go).

## Calls we made on ambiguities

- Routes match by longest prefix on whole path segments: `/api/users` never
  matches `/api/usersx`.
- Ambiguous paths (`..`, `//`, encoded slashes, double encoding) get 400, so a
  request can't pass one route's checks and reach another route's resource.
- Auth runs before rate limiting, so requests without a key never use up a
  real client's quota. API keys are never forwarded to any upstream.
- Per-IP limits use the connection's address, not `X-Forwarded-For`, which
  clients can forge.
- Timeouts cover the wait for response headers, so long streams aren't cut off.
- **Retries don't duplicate writes:** POST and PATCH are retried only when the
  request never reached the upstream, even though the example config allows
  retries on a POST route.

## How we tested

- **Tests run real HTTP** against a fake upstream that records what it
  received, with an injectable clock so time-based tests run instantly. They
  use the example config and a [second config](examples/alternate.yaml).
- **Tests were checked by breaking the code on purpose:** removing the rate
  limiter's mutex let 13 of 50 requests through instead of 10, and the tests
  caught it.
- **Fuzzing found a real bug early:** `//` slipped past the path check.

## The admin page (`-admin`)

`gateway -admin 127.0.0.1:8081 gateway.yaml` serves a live view of the running
gateway: every route the active config loaded with the pipeline actually built
for it, each route's circuit breaker state and in-flight count, per-route and
per-target counters (2xx/4xx/429/5xx/retried), and the last 50 requests.

We added it because the config alone does not tell you whether a policy is
*working*. The page makes rate limiting, retries, load balancing, and the
breaker tripping and recovering visible as they happen, which is how you debug
a gateway in production and the fastest way to show the features in a demo. Its
buttons send small bursts of real traffic through the gateway, sized from the
active config, so it works with any config of the same schema.

Design: one `Record` call per request, in the same place as the access log
([internal/metrics](internal/metrics/metrics.go)). Memory is fixed: one counter
set per configured route and target, and a 50-entry ring for recent requests, so
an unknown route or a flood of distinct paths cannot grow it. No header values
are stored, so an API key cannot reach the page. It listens on its own address,
off unless the flag is given, so it can never collide with a route in the
operator's config and can be bound where the public cannot reach it.

## How we used AI tools

Built with Amp. The human made the priority and scope calls; agents wrote the
code and checked each other.

- **Planning first:** the agent explained gateway concepts, we checked the
  design against Envoy's docs, and agreed on the build order before coding.
- **One main agent (Claude Opus) on the critical path,** building features in
  order, each with its tests.
- **Parallel threads with separate file ownership** (GPT-6.2 Astra) fixed
  review findings and built the retry/breaker/balancing loop at the same time,
  then merged cleanly.
- **Reviews from other models at each milestone:** Gemini 4 Neon (against the
  grading rubric), Claude Fable (bugs and security), and GPT-6.2 Astra (three
  rounds, including one that caught a regression our own fixes introduced).
- **An attack agent** ran the real binary and found an API key leaking to
  public routes and a stalled upload hanging forever. Both were fixed with
  regression tests.
- **An end-to-end proof** with a control run, described in the summary.

## Partially implemented features

- **Body transforms** (`request_transform.body.mapping`,
  `response_transform.body.envelope`): the config is parsed and validated, and
  the gateway logs "configured but not implemented" at startup. Requests pass
  through with their bodies unchanged. Header transforms on the same routes
  work.
- **Active health checks** (`health_check`): parsed and validated, logged as
  not implemented. Load balancing works, but it does not skip unhealthy
  targets: a request sent to a dead target gets 502 (retried if the route
  configures retry).
- **Stall protection:** the upload deadline is a total cap, not an idle
  timer, so a slow but steady large upload on a retry route gets 408.

## Known limits

- Behind a load balancer, every client shares the balancer's IP, so per-IP
  limits lump them together. The fix is a trusted-proxy setting.
- The listener is plain HTTP. In production, terminate TLS in front of it,
  keep upstreams reachable only through the gateway, and replace the example
  keys.
- A few edge cases from reviews are documented in commit messages and left
  for later: some POSTs Go's transport may resend on its own, a malformed
  chunked body reported as 502 instead of 400, and a breaker that doesn't count
  failures after an SSE stream has started.

## What we'd build next

**Finish the config schema**

- Active health checks, removing unhealthy targets from load balancing.
- Body transforms, limited to JSON and never applied to streams.

**A CLI for operators**

- `gatewaykit validate config.yaml`: check a config in CI before deploying.
- `gatewaykit routes`: print the route table and each route's pipeline.
- `gatewaykit explain GET /api/orders/1`: show which route matches and which
  policies would apply, without sending traffic.

**More gateway features**

- **Observability:** export the admin page's metrics as Prometheus, and add
  OpenTelemetry tracing alongside the access log.
- **Hot reload:** apply a new config without dropping connections.
- **More auth:** JWT/OAuth validation, mTLS to upstreams, per-consumer keys.
- **Per-consumer quotas,** and shared rate limits across gateway instances
  (e.g. Redis).
- **Traffic management:** canary and weighted releases, header-based routing,
  and request mirroring to test a new service with real traffic.
- **CORS, response caching, request size limits per route.**
- **Protocols:** WebSockets, HTTP/2 and gRPC upstreams.
- **Retry budgets,** so retries can't multiply load during an outage.
