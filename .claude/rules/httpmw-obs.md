---
paths:
  - "internal/httpmw/**"
  - "internal/obs/**"
  - "internal/server/**"
---

# Middleware and observability (`internal/httpmw`, `internal/obs`)

This rule applies when changing the global middleware chain, logging, Prometheus metrics, or health endpoints.

## Global middleware chain (`internal/httpmw`, `internal/server`)

`server.withGlobalChain` wraps routes in this order, outermost first: `surfaceErrors` → request-id → access log → rate limit → RED metrics → `Recover` → `server.unrouted` → mux.

- **`surfaceErrors`**: mounts surface-specific error writers (such as ACP's `WriteRouteError`, `.claude/rules/acp.md`) outermost so middleware and mux errors match the surface's schema.
- **Request ID**: keep inbound `X-Request-Id` if it contains visible ASCII, trimmed and capped at 64 bytes (matching Django's `X-Correlation-ID` limit); otherwise mint one.
- **Rate limiter**: stores the caller identifier in context (`ClientFrom` / `ClientBucket`) for downstream per-caller budgets (such as UCP discovery). `server.exceptInCluster` skips rate limiting for cluster-only routes (`/internal/*` and `POST /builder/assistant`, which has its own turn quota; storefront pods would otherwise share one bucket).
- **Metrics**: sits right outside `Recover` so it reads `r.Pattern` from the mux. Its `method` label keeps standard `net/http` methods and folds any other method to `other` (`methodLabel`). Never add a tenant label to Prometheus metrics.
- **Panic recovery**: `Recover` logs handler panics and preserves the access log and metrics (`500`, or the first status already sent). It re-panics `http.ErrAbortHandler` so `net/http` aborts silently. Because the MCP SDK runs tool handlers on separate goroutines, `mcptool.Add` recovers tool panics, logs the stack with outcome `panic`, and returns tool error `unavailable`. Panics in outer middleware fall to `net/http` (`Server.ErrorLog` in `serve.go`), which logs JSON at error and drops the connection without an access line or metric.

## Logging (`internal/obs`)

- Log with the request context whenever one is in scope (`sloglint` enforces this). The context handler attaches `request_id` (`obs.WithRequestID`) and `tenant` (`obs.SetTenant`, filled by tenant middleware or `/internal/*` handlers). Detached contexts (`context.WithoutCancel`) keep both.
- Use `obs.KeyTenant` (`tenant`), never `schema`, when naming a store without a request context.
- Route every log line through one JSON handler (`obs.NewLogger`). `cmd/gateway` builds it at `info` before config loads, updates `slog.LevelVar` from `LOG_LEVEL`, and adds `env` via `logging.configure`. Boot failures log one JSON `fatal` error line without credentials (`.claude/rules/config.md`) and exit `1`.
- Forward `go-redis` logs through `obs.RedisLogger` (`redis.SetLogger` in `newRedis`) as `redis client` with text in `detail` at `warn`, or `error` if the text contains `"panic"`.
- **Singleflight logging**: shared flights (tenant resolve, bearer probe, feed sweep, UCP profile fetch) run on the leader's detached context so their upstream lines log once under that leader's `request_id` and `tenant`. Log each caller's own refusal or outcome under its own request context outside the flight (`TestASharedResolveLogsEachOutcomeUnderItsOwnRequest`, `TestASharedProbeLogsEachOutcomeUnderItsOwnRequest`).

## Health endpoints

- `/healthz` is process-only.
- `/readyz` gates on Redis and startup checks (`started`: signing keys via `ucp.Keys.Checked`). Never gate readiness on Django, so agents receive actionable errors instead of `502`s.
- Start serving at boot while the signing-key check waits for Redis so pods booting during a Redis restart stay unready rather than crash-looping. No order webhook is signed before `ucp.Keys.Checked` passes (`ucp.Webhooks.Send`).
