---
paths:
  - "cmd/gateway/**"
  - "internal/modelloop/usage.go"
  - "internal/httpmw/shutdown.go"
  - "internal/mcptool/**"
  - "internal/checkout/flow.go"
  - "internal/config/redis.go"
---

# Serving and shutdown (`cmd/gateway`)

This rule applies when changing server wiring, shutdown timing, HTTP timeouts, or work that must finish during shutdown. `cmd/gateway` wires config, clients, and mux, then delegates serving to `serve` (`cmd/gateway/serve.go`).

## Shutdown timeline

1. **Pre-stop sleep (`10s`)**: Kubernetes runs the Deployment's `preStop` sleep before sending `SIGTERM`, giving Traefik time to drop the pod.
2. **Drain (`10s`)**: In-flight requests continue with live contexts so active Django calls are not aborted mid-flight.
3. **Cut (`httpmw.ErrShuttingDown`)**: Every request context is cancelled with cause `httpmw.ErrShuttingDown`. Because the MCP SDK only cancels a tool's context with its request from protocol `2026-07-28`, `serve` also attaches the cut via `httpmw.WithShutdown` and `mcptool.Add` cancels each tool handler via `httpmw.UntilShutdown`.
4. **Final window**: Open work finishes before forced close:
   - Streams write their final event (chat sends `turn_failed`, builder assistant sends `shutting_down`), then report AI usage via `modelloop.Reporter` (one Django POST and one Redis SET on `context.WithoutCancel`, bounded by one `UPSTREAM_TIMEOUT`).
   - Any order completion detached before the cut finishes within `completionTail` (`checkout.CompletionTail` + `1s` `answerSlack`). Its post-order steps (settle idempotency key, release session lock) each run on a `Store.Settling` context bounded by one `UPSTREAM_TIMEOUT`.
5. **Force close**: After `drain + final`, remaining connections are closed, logged at warn, and the process exits `0`.

## Timeouts and Redis deadlines

- **Final window size**: `max(5s, completionTail)`. At `UPSTREAM_TIMEOUT=10s`, `final` is `51s` and total shutdown is `61s`. The Deployment's `terminationGracePeriodSeconds` must cover the `10s` sleep, `61s` shutdown, and a `5s` margin (`76s`). Each extra second of `UPSTREAM_TIMEOUT` adds `5s` to both; the infrastructure pre-commit check enforces this.
- **Redis deadlines**: `config.RedisOptions` sets `ContextTimeoutEnabled: true` so every Redis command honours its context deadline and never retries past it.
- **Request holding**: Both checkout surfaces keep the request open while completion finishes. ACP calls the flow directly; the stateless MCP handler returns only after its tool returns.
- **HTTP server timeouts**: `ReadHeaderTimeout` is `10s`. `ReadTimeout` is `30s` (half of Traefik's `60s` entrypoint `readTimeout`) and is cleared once the body is read so streams outlive it. `IdleTimeout` is `120s` (above Traefik's `90s` backend idle timeout). Never set `WriteTimeout` because it cuts SSE and streamable MCP.

Guards: `TestACompletionsStepsAfterItsOrderFitTheShutdownWindow`, `TestServeWaitsForAToolThatOutlivesItsRequest`.
