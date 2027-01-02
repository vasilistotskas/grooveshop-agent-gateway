---
paths:
  - "internal/django/**"
  - "contract/**"
  - "testdata/fixtures/django/**"
---

# Django client and consumer contract

This rule applies when changing `internal/django`, its recorded fixtures, or `contract/django-consumer.openapi.json`.

## Client conventions (`internal/django`)

### Headers and caller relay

- Tenant-scoped calls send `X-Forwarded-Host: <tenant domain>`, `X-Forwarded-Proto: https`, and `X-Language`.
- Every call (tenant-scoped or not) sends `X-Internal-Gateway` set in `Client.do` and nowhere else. Django uses it for throttles, agent order attribution, checkout IDs, and `feature_gate:refused` logs; it is omitted from the consumer contract.
- Every call with a request context sends its request ID as `X-Correlation-ID`.
- `django.RelayCaller` (mounted in `server.New`) relays `CF-Connecting-IP` as `X-Real-IP`, plus `X-Forwarded-For`, `X-Origin-Verify`, and `User-Agent` as received so Django throttles and idempotency scopes see the visitor, not the pod. Never relay inbound `X-Real-Ip` (Traefik's peer).
- `ResolveTenant` detects whether Django recognised the internal token by key presence of `acpBearerToken` (decoded beside `TenantConfig` in `tenantResolve`, never inside it). Absent or null `aiProfile` means no AI profile is configured.

### Retries, idempotency, and redirects

- Retry `GET` twice on `5xx` or lost connections (before headers or during body read). Never retry after `UPSTREAM_TIMEOUT` or a cancelled context.
- Send mutations, `/readyz` pings, and `GetCart` with no cart ID (Django creates a guest cart) once.
- Send `Idempotency-Key` only on endpoints Django deduplicates by it (`core/middleware/idempotency.py`), currently chat's `add_to_cart`, because `net/http` retries requests carrying `Idempotency-Key` on dead keep-alive connections.
- `POST /order` sends no `Idempotency-Key`; Django deduplicates by `agentCheckout` in the body (trusted beside `X-Internal-Gateway`) and returns `201` on repeat. Retry decisions belong to `checkout.Flow` (`ORDER_CREATE_ATTEMPTS`), never the transport.
- Builder draft writes (`PUT /builder/documents/{key}/draft`, `POST /builder/documents/{key}/versions/{number}/restore`) and share links (`POST /builder/preview-links`) run once via `c.send` using `If-Match` or `revisions` for concurrency control.
- Staff action runs (`POST /agent/staff/actions/{name}`, `RunStaffAction`, `200` or `202` `StaffActionRun`) and reads (`POST /agent/staff/actions/{name}/read`, `ReadStaffAction`) run once via `c.send`; failed reads report `unavailable`. Proposals read via `GET /agent/staff/proposals/{id}` (`StaffProposal`).
- Never follow redirects: return `ErrUpstreamDown` without retrying (even if the redirect body is cut).

### Errors and metrics

- Branch on sentinels in `internal/django/errors.go` with `errors.Is`, never on raw status codes: `ErrNotFound`, `ErrConflict`, `ErrValidation`, `ErrThrottled`, `ErrUpstreamDown`, `ErrUnauthorized`, `ErrForbidden`, `ErrCartUnreachable`, `ErrCartTokenRefused`, `ErrCartHasUnpaidOrder`, `ErrTotalChanged`, `ErrCartChanged`, `ErrLegalDocumentChanged`, `ErrLegalDocumentUnavailable`.
- Log error responses at debug with the route template, status, and Django `code` — never Django's `detail`.
- Body read failures return `ErrUpstreamDown` (or `context.Canceled` if the caller hung up). Complete invalid JSON returns a decode error. Context deadlines return `ErrUpstreamDown` and are logged; caller cancellations wrap `context.Canceled` only and are not logged. Transport errors name the route template.
- Count each attempt once when finished (`canceled`, `error`, or HTTP status), with duration covering headers and body read.

### Cart targeting

- Django answers an unreachable anonymous cart (a signed-in shopper's or deleted guest cart) with `200`/`201` and a new guest cart. Every cart call naming a cart checks `servedNamed` and returns `ErrCartUnreachable` on mismatch, except `RemoveCartItem` (`204` has no body; `TestCartCallsWithoutATokenNameTheCart`).
- Signed-in chat shoppers pass `django.CartToken` in context. Allowlisted cart routes (`cartTarget`) send `X-Cart-Token` instead of `X-Cart-Id` and trust the returned cart (`401` maps to `ErrCartTokenRefused`).
- Read-only shipping calls (`/shipping/options`, BOX NOW `lockers/nearest`, `shippingCartHeaders`) and `LookupOrder` (`POST /order/lookup`) forward `X-Cart-Token` when present. Stock and payment calls never carry it.

## Consumer contract (`contract/django-consumer.openapi.json`)

`encoding/json` zero-fills missing fields, so a dropped Django field would serve wrong data silently. `contract/django-consumer.openapi.json` declares every endpoint, credential, query parameter, request body, and decoded response property the gateway relies on. `api-contract.sh` runs `oasdiff breaking` against Django's `schema.yml` to block breaking releases.

- **Never edit manually**: `internal/django/contract_test.go` generates the file from its call registry and DTO reflection. Regenerate with `go test ./internal/django -run TestDjangoConsumerContract -update`.
- **Every call is registered**: `TestDjangoContractCoversEveryCall` parses all non-test `Client` methods and fails if any `c.get`/`c.send` call is missing or disagrees on path, method, query keys, credential, or types. Paths must be templated literals (concrete path in `rawPath`). Endpoints absent from Django's OpenAPI schema belong in `outsideOpenAPI` with a reason (`Ping` and `StaffIssuerScopes`, which uses `request.atRoot`). Free-form object bodies (`StaffActionArgs`) use a named map type with no component name.
- **Credentials (`auth`)**: empty means anonymous (refuses Django adding auth). Endpoints Django serves anonymously that receive a credential belong in `anonymousWithCredential` (`ResolveTenant`). Keep `agentAuth` (shopper) separate from `staffAgentAuth` (staff), and pick the right staff auth kind (`anyStaffToken` for shared assistant/adminmcp reads, `staffTokenAuth` for `BuilderStaffSession`, `staffAgentAuth` for the rest) — naming fewer kinds silently drops the guard.
- **Struct tags**: Go types drive required/nullable (value = required non-null; pointer = optional and nullable unless `omitempty`; `omitempty` = optional). Use `contract:` tags only where Django's schema is intentionally looser and readers handle zero values: `optional`, `nullable`, `untyped` (`oneOf`), `undocumented` (e.g. `aiProfile`), `format=email|uri|double`, `pattern=<regexp>`, `maxLength=<n>` (`lengths.go`, `docs/redis-room.md`). Match Django's JSON wire type (`targetPrice` is `json.Number`). Never tag a field to silence a real break.
- **Local verification**: `oasdiff` uses `--flatten-allof` and `--severity-levels contract/oasdiff-levels.txt` (removing optional read properties or changing request body types/formats is an error; enum/union growth, undeclared max lengths, request ranges, and query/path parameter types are informational):

```bash
docker run --rm -v "$PWD/contract:/c" tufin/oasdiff:<pinned> breaking \
  --flatten-allof --severity-levels /c/oasdiff-levels.txt \
  --allow-external-refs=false --fail-on ERR -- \
  /c/django-consumer.openapi.json \
  https://raw.githubusercontent.com/vasilistotskas/grooveshop-django-api/<tag>/schema.yml
```

## How to add a Django call

1. Add a `Client` method using `c.get` or `c.send` with a minimal camelCase DTO (money as `json.Number`).
2. Add a recorded response under `testdata/fixtures/django/` and a decode test.
3. Register the call and its credential in `internal/django/contract_test.go`.
4. Run `go test ./internal/django -run TestDjangoConsumerContract -update` and commit `contract/django-consumer.openapi.json`.

Guards: `TestDjangoContractCoversEveryCall`, `TestDjangoConsumerContract`, and `.github/workflows/api-contract.yml`.
