---
paths:
  - "internal/httpmw/**"
  - "internal/obs/**"
  - "internal/server/**"
---

# Middleware, logs and health

Read this before you change the middleware that every request passes, how the gateway logs, its metrics or its health
endpoints. The code wins over this page.

## The middleware chain

`server.withGlobalChain` builds it. From the outside in:

| Layer | Does |
|---|---|
| `surfaceErrors` | Mounts a surface's own error shape on its paths ([acp.md](acp.md)) |
| Request id | Keeps an inbound `X-Request-Id`: its visible ASCII, trimmed and cut to 64 bytes, which is what Django keeps. Otherwise it makes one |
| Access log | One line a request. It installs the slot for the store's name |
| Rate limit | Per caller. It also names the caller on the context (`ClientFrom`), for budgets further in, such as UCP discovery |
| `django.RelayCaller` | Puts the caller's address and browser on the context, for the calls to Django ([django-client.md](django-client.md)) |
| Metrics | Rate, errors, duration. It sees the route pattern that the mux sets |
| `Recover` | Turns a panic into a 500 |
| The mux | Through `server.unrouted`, which answers its 404 and 405 |

- The rate limiter skips the routes that only the cluster reaches (`server.exceptInCluster`): `/internal/*`
  and the page editor's assistant. The storefront's pods would put every editor in one bucket. The assistant's
  turn quota bounds it instead.
- The `method` label is one of `net/http`'s methods, else `other` (`methodLabel`). **Never add a label whose
  values a client chooses, and never a store label.**

### Panics

| Where | What happens |
|---|---|
| A handler | `Recover` logs it. The request keeps its access line and its metric, as a 500, or as the status already sent |
| An MCP tool | The SDK runs it on a goroutine of its own, out of `Recover`'s reach. So `mcptool.Add` recovers it: the stack is logged, the call's outcome is `panic`, and the caller gets `unavailable` |
| The middleware itself | `net/http` recovers it, drops the connection and logs it at error through the gateway's logger (`Server.ErrorLog`). No access line, no metric |
| `http.ErrAbortHandler` | Passed on to `net/http`, which aborts the answer without a word |

## Logging (`internal/obs`)

- Log with the context whenever one is in scope. `sloglint` enforces it. The handler then adds `request_id` and
  `tenant`.
- The tenant middleware fills `tenant` with `obs.SetTenant`, and the `/internal/*` routes do so from their
  body.
- A context from `context.WithoutCancel` keeps both. So detached work still names its request.
- Where no request context names the store, use the key `tenant` (`obs.KeyTenant`), never `schema`.

**Every line is JSON, through one handler.**

- `cmd/gateway` builds the logger before it loads the configuration, at info until `LOG_LEVEL` is known. `env`
  is added after that (`logging.configure`).
- A failed start is one `fatal` line at error, and the process exits 1. It never repeats a value that can carry
  a credential ([config.md](config.md)).
- go-redis logs through it too (`obs.RedisLogger`): `redis client` at warn, its text in `detail`. A panic that
  go-redis recovered is at error, so that no `LOG_LEVEL` hides it.

### Work that several requests share

The tenant resolve, the bearer probe, the feed sweep and the profile fetch run once for all who wait
(`singleflight`).

- The work runs on the context of the request that started it, detached. Its lines carry that request's id.
- **What each request then answers, it logs itself, with its own context, outside the shared work.** Guards:
  `TestASharedResolveLogsEachOutcomeUnderItsOwnRequest`, `TestASharedProbeLogsEachOutcomeUnderItsOwnRequest`.

## Health

| Endpoint | Says |
|---|---|
| `/healthz` | The process runs |
| `/readyz` | Redis answers, and the check of the signing keys at start has passed (`ucp.Keys.Checked`) |

- **Never let Django decide readiness.** With Django down, agents must get an error they can act on, not a 502.
- The server answers from its start, while the signing-key check waits for Redis. So a pod that starts during a
  Redis restart is not ready, and does not crash in a loop.
