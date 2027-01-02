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

Read this before you change how the server starts and stops, a server timeout, or work that must finish while a pod
stops. The code wins over this page.

`cmd/gateway` wires configuration, clients and mux. `serve` (`serve.go`) is its one piece of logic.

## What happens at SIGTERM

| Step | Lasts | What happens |
|---|---|---|
| Before the signal | 10 s | The Deployment's `preStop` sleep, in which Traefik drops the pod |
| Drain | 10 s | Running requests go on with live contexts. Cancelling them now would abort calls to Django midway |
| The cut | | Every request's context is cancelled with the cause `httpmw.ErrShuttingDown` |
| Final window | 51 s with `UPSTREAM_TIMEOUT=10s` | What is still open finishes (below) |
| Close | | What is left is closed and logged at warn. The process exits 0 |

- The MCP SDK ends a tool's context with its request only from protocol 2026-07-28. So `serve` also carries the
  cut as a value (`httpmw.WithShutdown`), and `mcptool.Add` ends each handler's context on it
  (`httpmw.UntilShutdown`).

## What runs in the final window

- **A stream writes its last event.** The chat sends its error, the page editor's assistant its
  `shutting_down`. Then each reports the turn's AI usage: one call to Django and one to Redis, within one
  `UPSTREAM_TIMEOUT` (`modelloop.Reporter`).
- **An order completion finishes** that had left its caller before the cut
  ([docs/checkout-completion.md](../../docs/checkout-completion.md)). `completionTail` is its budget, the key
  settle, the lock release and a second to write the answer (`answerSlack`).

Both checkout surfaces keep the request open until the completion ends: ACP's handler calls the flow, and the MCP
handler returns only after its tool (`TestServeWaitsForAToolThatOutlivesItsRequest`).

## Keep the window long enough

- The window is the longer of 5 seconds for a stream (`streamFinal`) and `completionTail`.
- A new step after an order must be counted in `checkout.CompletionTail`.
  `TestACompletionsStepsAfterItsOrderFitTheShutdownWindow` counts the steps and their limits.
- Kubernetes must wait for the sleep, the drain, the window and 5 seconds more:
  `terminationGracePeriodSeconds` is 76 with `UPSTREAM_TIMEOUT=10s`. Each second of `UPSTREAM_TIMEOUT` adds 5 to
  it. A pre-commit check in `grooveshop-infrastructure` refuses a value that does not follow.
- Every Redis command ends at its context's deadline, and is not retried past it
  (`ContextTimeoutEnabled` in `config.RedisOptions`). Keep that: the steps above count on it.

## Server timeouts

| Timeout | Value | Why |
|---|---|---|
| `ReadHeaderTimeout` | 10 s | |
| `ReadTimeout` | 30 s | Half of Traefik's. The server clears it once the body is read, so streams outlive it |
| `IdleTimeout` | 120 s | Above Traefik's 90 s, so that Traefik closes an idle connection first |
| `WriteTimeout` | **None. Never set it** | It would cut every stream |
