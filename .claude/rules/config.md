---
paths:
  - "internal/config/**"
  - ".env.example"
---

# Configuration (`internal/config`)

Read this before you add or change an environment variable. `.env.example` lists every one with a value for
development, which is not always the default (`ENV` is `development` there, and `production` by default); some have no
default and must be set. The defaults are in `config.Load`. The code wins over this page.

- **Settings of a store never belong here.** They come from Django's `tenant/resolve` with each request
  ([tenant.md](tenant.md)).
- A value that would start and then misbehave stops the start (`config.Load`).
- `ENV` (`production`, `staging`, `development` or `test`) is turned into settings here:
  `AllowLocalWebhooks`, `PaymentHandlerEnv` and the shortest internal secret. No handler compares `ENV`.
  Staging has production's network rules with the sandbox payment label.

## What stops the start

| Setting | Refused when |
|---|---|
| `ENV`, `LOG_LEVEL` | Unknown |
| Any number or duration | Zero or below |
| `DJANGO_BASE_URL` | Not an absolute http(s) URL with a host, or with user info, a query or a fragment |
| An image URL template | Without `{assets_host}` and `{path}`, with a placeholder other than those and `{schema}`, or with a `#`. Write a colour as `%23`, because a client never sends a fragment |
| `INTERNAL_EVENTS_SECRET` | Not a valid header value, or in production and staging shorter than `minInternalSecretLen` |
| `SIGNING_KEY_ENCRYPTION_KEY` | Missing in any `ENV`, or not standard base64 of exactly 32 bytes |
| `FEED_STALE_TTL` | Shorter than `FEED_FRESH_TTL` |
| `ORDER_CREATE_ATTEMPTS` | Above 5. Django allows 10 order creations a minute for a cart, and the next complete needs the other half |
| `ORDER_CREATE_RETRY_DELAY` | The waits between the attempts take `UPSTREAM_TIMEOUT` or more, because all attempts share that one timeout |
| `REDIS_ROOM_BYTES` | Below `minRedisRoom` ([docs/redis-room.md](../../docs/redis-room.md)) |
| `STOREFRONT_DEFAULT_LOCALE` | Missing, or not a bare language code |
| `BUILDER_REFERENCE_MAX_BODY_BYTES` | Too small for the other limits of a reference ([builder-plan-mode.md](builder-plan-mode.md)) |

- `SIGNING_KEY_ENCRYPTION_KEY` is checked once more when Redis answers. The process ends when Redis holds sealed
  signing keys and this key opens none of them (`ucp.Keys.AwaitKEK`). It also derives the key for the approval
  requests of `/mcp/admin`.
- `STOREFRONT_DEFAULT_LOCALE` is the storefront build's `DEFAULT_LOCALE`: the language of its pages without a
  prefix, on every store, whatever the store's own default is.
- `UCP_SIGNATURE_MAX_AGE` and `UCP_SIGNATURE_CLOCK_SKEW` bound `created` and `expires` of a platform's signature.
- `AI_BUDGET_CHECK_TTL` is how long Redis keeps a store's AI budget status from Django.

## A refusal never repeats a credential

The message becomes the log line of the failed start. So it names the variable, and never the value of one that
can carry a credential:

- the base URLs, the hosts and the image URL templates, which can hold user info;
- the internal secret and the key-encryption key, which is never logged anywhere;
- a `REDIS_URL` that does not parse. `config.RedisOptions` drops the library's reason too, which repeats the URL.

Guard: `TestLoadRefusalsNeverRepeatACredential`.
