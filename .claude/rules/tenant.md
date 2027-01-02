---
paths:
  - "internal/tenant/**"
---

# Tenant resolution (`internal/tenant`)

This rule applies when changing the tenant resolver, its caches, or the tenant middleware. It covers how hosts map to stores, how per-tenant credentials stay out of Redis, and how to add a tenant config field.

## Resolution and middleware

- Read the tenant from the real `Host` header only. Ignore inbound `X-Forwarded-Host` so callers cannot spoof it to switch stores.
- Lookups check process memory (`TENANT_CACHE_TTL`, default `5m`), then Redis (`ag:tenant:<version>:{host}`), then Django `tenant/resolve`. Singleflight coalesces concurrent calls per host, and negative lookups cache for `TENANT_NEGATIVE_CACHE_TTL` (default `1m`).
- Answer `404` when Django does not know the host and `503` on any other resolution failure.
- Log resolution failures under each request's own `request_id`, unless the caller hung up (`context.Canceled`), which logs nothing. Shared singleflight calls log under the `request_id` of the request that started them (`.claude/rules/httpmw-obs.md`).
- Count each served answer once on `gateway_tenant_cache_total` where it returns (`hit`, `redis_hit`, `miss`, `negative`, `stale`). Never count a failure.

## Credentials in memory only

Per-tenant credentials (`aiProfile`, `acpBearerToken`) stay in process memory and are never written to Redis. `publicConfig` clears them before storing the Redis entry.

- Use `MiddlewareWithSecrets` on routes that need credentials (`/chat`, `/acp/*`). It calls `EnsureSecrets` to top up a Redis-tier tenant through `fromDjango`.
- A top-up rewrites the public Redis entry and counts on `gateway_tenant_cache_total`, just like a plain resolve. If Django answers `404`, cache the negative entry in memory and Redis and return `404`.
- `EnsureSecrets` serves credentials only if the returned `SchemaName` matches the store the request resolved (`errAnotherStore`). A caller that joined a flight before a host moved gets nothing from the old store.
- `memEntry.held` keeps the last live tenant this pod fetched from Django across Redis hits. `storeLocked` retains `held` only while the host maps to the same `SchemaName`, and drops it if the store is gone or the host moved.
- An ACP bearer or chat key rotated in Django is refused within one `TENANT_CACHE_TTL` while Django answers, and within two while Django is unreachable.

## Degraded modes

### When Django cannot provide credentials

When Django is down or does not recognise the gateway's internal token, `rememberLocked` decides the credential answer once inside the same lock section as the call that discovered the fault (`serveStale`, unrecognised `fromDjango`, or `answerSecrets`).

- If `held` credentials exist and `now < secretsUntil` (two `TENANT_CACHE_TTL`s after fetch), serve the entry's current config with `withCredentials` applied and `Stale` set.
- Otherwise, return the error wrapped in `errNoCredentials` so the route answers `503`.
- Remember this decision on `memEntry.topUp` for `TENANT_NEGATIVE_CACHE_TTL`, capped at `secretsUntil`. A fresh recognised answer from Django clears it.
- Log the remembered decision once, by the first credential caller that receives it (`receiveLocked`, `logTopUp`). A plain resolve never logs it (it logs only the stale config warning), and the middleware does not re-log `errNoCredentials`.
- At most one Django call and one error line occur per decision. A resolve and a top-up each decide at most once per host per pod per negative TTL; a resolve hitting the outage while a top-up answer is remembered decides again.
- Never replace `memEntry.tenant` with the remembered answer. Plain routes keep serving the freshest config without credentials. The held answer keeps the config active when it was decided, so feature gates stay consistent; a Redis refill reaches credential routes once the remembered answer expires.

### Unrecognised internal token

If Django answers `tenant/resolve` without recognising the gateway's internal token (for example, after a one-sided secret rotation):

- Log once at error: `"Django did not recognise the gateway's internal token"`.
- Cache the response as a public config in memory and Redis, never as a store without credentials.
- Plain routes serve it and count `miss`. Credential routes take the failed top-up path above and count a held answer as `stale`.
- Once Django recognises the token again, credentials load within one negative TTL.

### Stale public config

- A stale public config (`serveStale`) carries no credentials and has no age bound.
- Never replace a live entry that another flight stored meanwhile.

## Cache key version

`ag:tenant:<version>:{host}` versions the cached `TenantConfig` shape. Bump `redisKeyVersion` in `internal/tenant/resolver.go` whenever the shape changes, so pods never decode an older pod's entry with zero values for new fields.

- `TestCachedShapeMatchesKeyVersion` pins the shape to a golden in `internal/tenant/cacheguard_test.go`. Update the golden alongside `redisKeyVersion`.
- Tag fields that Django sends only to authenticated gateway calls with `contract:"undocumented"`. `TestPublicConfigClearsEveryUndocumentedField` verifies by reflection that `publicConfig` clears every one.

## How to add a per-tenant config field

Add per-tenant settings to `django.TenantConfig` (from `tenant/resolve`), never to environment variables:

1. Add the field to `django.TenantConfig`, update the recorded fixture, and regenerate `contract/django-consumer.openapi.json`.
2. Bump `redisKeyVersion` in `internal/tenant/resolver.go` and update the golden in `internal/tenant/cacheguard_test.go`.
3. If the field is a credential, tag it `contract:"undocumented"`, clear it in `publicConfig`, and restore it in `withCredentials`.

Guards: `TestCachedShapeMatchesKeyVersion`, `TestPublicConfigClearsEveryUndocumentedField`, `TestWithCredentialsRestoresWhatPublicConfigClears`.
