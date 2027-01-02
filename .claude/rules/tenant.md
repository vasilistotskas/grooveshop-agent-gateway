---
paths:
  - "internal/tenant/**"
---

# Which store a request is for (`internal/tenant`)

Read this before you change how a host becomes a store, the caches behind it, or how a store's credentials are kept.
The code wins over this page.

## From a host to a store

1. **Read the store from the real `Host` header only.** Never from `X-Forwarded-Host`, or a caller could switch
   stores.
2. Look in the pod's memory (`TENANT_CACHE_TTL`), then in Redis (`ag:tenant:<version>:{host}`), then ask Django's
   `tenant/resolve`. Requests that miss at the same time share one call.
3. Remember a host that Django does not know for `TENANT_NEGATIVE_CACHE_TTL`.

| Result | Answer |
|---|---|
| Django does not know the host | 404 |
| Django cannot be asked, and an older config is known | That config, marked stale |
| Django cannot be asked, and nothing is known | 503 with an error line |
| The caller hung up | Nothing is logged |

- Each request logs its own failure, under its own id. The lines of the shared call carry the id of the request
  that started it ([httpmw-obs.md](httpmw-obs.md)).
- `gateway_tenant_cache_total` counts the answer each lookup serves, once, where it returns it. A failure is not
  counted.

### A stale config

- It carries no credentials, and its age has no limit.
- It never replaces an entry that another call made live meanwhile.

## Credentials stay in memory

A store's `aiProfile` and `acpBearerToken` are in the process's memory only. Redis holds the public config.

- A route that needs them uses `MiddlewareWithSecrets`: `/chat`, `/acp/*` and the page editor's assistant. When
  the store came from Redis, `EnsureSecrets` asks Django for them (a **top-up**).
- A top-up goes the way of a normal resolve (`fromDjango`): it is counted, and writes the public entry to Redis.
  A 404 is a 404 here too, and is remembered in memory and Redis.
- Serve credentials only for the store that the caller's request resolved (`errAnotherStore`). A caller may
  join a call that was decided before the host moved to another store.

### Credentials held from before

An entry in memory keeps the last store this pod got from Django (`memEntry.held`), also when Redis refreshed the
entry since. They belong to a store, not to a host. So `storeLocked` drops them when the host belongs to another
`SchemaName`, or the store is gone.

### How fast a rotated credential stops working

An ACP bearer or a chat key that was changed in Django is refused by a pod within one `TENANT_CACHE_TTL` while
Django answers, and within two while it does not.

## When Django cannot give the credentials

Django is down, or it did not recognise the gateway's internal token. The answer for routes that need
credentials is then decided **once**, under the lock, by the call that found out (`rememberLocked`).

| This pod | The answer |
|---|---|
| Holds credentials that it fetched less than two `TENANT_CACHE_TTL`s ago (`secretsUntil`) | The entry's current config with them (`withCredentials`), marked `Stale` |
| Otherwise | The failure, wrapped in `errNoCredentials`. The route answers 503 |

- The decision is remembered for the negative TTL (`memEntry.topUp`), never past `secretsUntil`. So Django is
  asked once in that time, not once for each request.
- It is logged once, by the first caller that needed credentials (`receiveLocked`, `logTopUp`). The middleware
  does not log it again. A route that needs none logs only the warning about the stale config.
- A normal resolve that meets the outage while such an answer is remembered decides again.
- **It never replaces the entry's store.** The other routes keep serving the freshest config, without
  credentials. The remembered answer carries the config of the moment it was decided, so a newer one from Redis
  reaches the credential routes only when it ends.
- A fresh answer in which Django recognises the token ends it at once.

### Django did not recognise the internal token

This happens when the secret was rotated on one side only.

- It is logged once at error: "Django did not recognise the gateway's internal token".
- The answer is cached as a public config, **never as a store without credentials**.
- Routes without credentials serve it, counted as a `miss`. The others follow the table above, and a held answer
  counts as `stale`.
- Once Django recognises the token, credentials load within one negative TTL.

## The cache key's version

Bump `redisKeyVersion` (`internal/tenant/resolver.go`) when a field is added to `TenantConfig`. Otherwise an entry
that an older pod wrote gives the new field its zero value.

- `TestCachedShapeMatchesKeyVersion` holds the shape to the version through a golden in
  `internal/tenant/cacheguard_test.go`. A changed shape fails until you update it.
- A field that Django sends only to the gateway's own call is tagged `contract:"undocumented"`. `publicConfig`
  clears each before Redis, and `TestPublicConfigClearsEveryUndocumentedField` finds them by itself.

## How to add a setting of a store

Never add it as an environment variable.

1. Add the field to `django.TenantConfig` and to its recorded response.
2. Generate the consumer contract again ([django-client.md](django-client.md)).
3. Bump `redisKeyVersion`, and update the golden.
4. For a credential: tag it `contract:"undocumented"`, clear it in `publicConfig`, and restore it in
   `withCredentials` (`TestWithCredentialsRestoresWhatPublicConfigClears`).
