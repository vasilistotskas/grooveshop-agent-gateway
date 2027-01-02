---
paths:
  - "internal/config/**"
  - ".env.example"
---

# Configuration (`internal/config`)

This rule applies when changing environment variables, `config.Load()`, or `.env.example`. Per-tenant values come from Django `tenant/resolve` at request time and never belong in environment variables.

## Fail-fast validation

`config.Load()` refuses to boot on any value that would misbehave at runtime:

- **Enums**: `ENV` must be `production`, `staging`, `development`, or `test`. `LOG_LEVEL` is parsed once into `Config.LogLevel`.
- **`ENV` folding**: `Load()` derives `AllowLocalWebhooks`, `PaymentHandlerEnv`, and the minimum secret length from `ENV` so handlers never compare environment strings. Staging sets `ENV=staging` (production network rules, sandbox payment handler label).
- **URLs and templates**: `DJANGO_BASE_URL` must be an absolute `http(s)` URL with a host and no user info, query, or fragment. Image URL templates must contain `{assets_host}` and `{path}`, allow only `{schema}` as an extra placeholder, and never contain `#` (use `%23` for colours).
- **Secrets**: `INTERNAL_EVENTS_SECRET` must be a valid HTTP header value (no control characters or leading/trailing whitespace) and at least `minInternalSecretLen` (32) in production and staging. `SIGNING_KEY_ENCRYPTION_KEY` is required in every `ENV`, must be standard base64 of 32 bytes, and is never logged; it also derives the key for `/mcp/admin` approval request states (`.claude/rules/adminmcp.md`). Once Redis connects, `ucp.Keys.AwaitKEK` exits the process if the key cannot open any sealed signing key in Redis.
- **Locale**: `STOREFRONT_DEFAULT_LOCALE` is required (a lowercase language code) and matches the storefront build's `DEFAULT_LOCALE` (`i18n/locales.ts`), which renders unprefixed pages for every tenant.
- **Numeric bounds**: every numeric or duration setting must be positive, including `AI_BUDGET_CHECK_TTL` (`60s`), `UCP_SIGNATURE_MAX_AGE` (`5m`), and `UCP_SIGNATURE_CLOCK_SKEW` (`1m`). `FEED_STALE_TTL` must not be shorter than `FEED_FRESH_TTL`. `REDIS_ROOM_BYTES` (default `20 MiB`, `docs/redis-room.md`) must be at least `minRedisRoom` (`4 MiB`).
- **Order retry budget**: `ORDER_CREATE_ATTEMPTS` (default `3`) must not exceed `5` (half of Django's 10/minute per-cart limit, leaving room for a resuming complete). Total retry wait between attempts (`ORDER_CREATE_RETRY_DELAY`, default `2s`) must stay below `UPSTREAM_TIMEOUT` because all attempts share one timeout (`checkout.OrderRetry`).

## Credential-safe errors

Refusal errors become the boot failure log line. Name the failing variable, and never echo values that may carry credentials:

- Base URLs, hosts, and image URL templates (may contain user info).
- `INTERNAL_EVENTS_SECRET` and `SIGNING_KEY_ENCRYPTION_KEY`.
- `REDIS_URL` parse errors: `config.RedisOptions` drops `go-redis` and `net/url` error text because they echo the URL.

Guard: `TestLoadRefusalsNeverRepeatACredential`.
