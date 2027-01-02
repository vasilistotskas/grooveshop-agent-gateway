---
paths:
  - "internal/django/**"
---

# The Django client (`internal/django`)

Read this before you add or change a call to Django. What the gateway declares that it needs from Django is in
[django-consumer-contract.md](django-consumer-contract.md). The code wins over this page.

## What every call sends

| Header | On | For |
|---|---|---|
| `X-Forwarded-Host` (the store's domain), `X-Forwarded-Proto: https`, `X-Language` | Every call for a store | Django finds the store by it |
| `X-Internal-Gateway` (the internal secret) | Every call | Django tells the gateway apart: its throttles, an agent order's source and checkout id |
| `X-Correlation-ID` (the request's id) | Every call made with a request's context | Django logs the call under it |
| `X-Real-IP` from `CF-Connecting-IP`, and `X-Forwarded-For`, `X-Origin-Verify`, `User-Agent` as received | A call made while serving a request (`django.RelayCaller`) | Django's throttles and idempotency scopes see the visitor, not the pod |

- Set `X-Internal-Gateway` in `Client.do` and nowhere else. It is not a credential of a single call, so the
  contract does not name it.
- Relay what came in, and decide nothing. Django believes the address only beside a correct
  `X-Origin-Verify`. Never relay the inbound `X-Real-Ip`, which is Traefik's own peer.

## Is a call sent again?

| Call | Sent |
|---|---|
| A GET | Up to three times: after a 5xx, or a connection lost before or during the answer |
| A GET cut by `UPSTREAM_TIMEOUT`, or whose context ended | Once. A Django that hangs must not get it three times |
| A call that changes something, the `/readyz` ping, and `GetCart` without a cart, for which Django creates one | Once |

- Whether an order is sent again is decided by `checkout.Flow`, never here.
- **`net/http` itself sends a request with an `Idempotency-Key` again** when a kept connection dies before the
  first byte. So send that header only on a call that Django deduplicates by it: today the chat's
  `add_to_cart`.
- `POST /order` carries none. Django keeps one order for each `agentCheckout` in the body, believed only beside
  the internal secret, and answers a repeat with that order.
- The page builder's draft writes carry none either. `If-Match`, or the `revisions` of a preview link, guards
  them.
- A store action's run and read are sent once (`RunStaffAction`, `ReadStaffAction`). A lost read is
  `unavailable`, so that the caller may try again.
- Never follow a redirect. It is `ErrUpstreamDown`, and not retried.

## Errors

Branch with `errors.Is` on the sentinels of `errors.go`, never on a status number.

| What happened | Error | Logged |
|---|---|---|
| Django refused | The sentinel of its status or code | At debug: the route's template, the status and Django's `code`, never its detail |
| No answer, a body that was cut, a deadline of the gateway's own | `ErrUpstreamDown` | Yes |
| The caller hung up, shutdown included | Wraps `context.Canceled` only | No |
| A complete body that is not the JSON expected | A decode error | |

- An error of the transport names the route's template, like the metric label, never the whole path.
- Each attempt is counted once, when it is over: `canceled`, `error`, or its status. Its duration covers the
  headers and the body.

## Carts

**Django never refuses a cart that an anonymous caller cannot reach.** It answers 200 or 201 with a new guest
cart, and acts on that one. This happens for a signed-in shopper's cart, and for a deleted guest cart.

- So every call that names a cart checks which cart answered (`servedNamed`), and returns
  `ErrCartUnreachable` for another. `RemoveCartItem` cannot: its 204 has no body
  (`TestCartCallsWithoutATokenNameTheCart`).
- A signed-in chat shopper's cart is reached only with the cart token on the context (`django.CartToken`).
  The routes that accept it (`cartTarget`) send `X-Cart-Token` instead of `X-Cart-Id`, and trust the cart it
  resolves to. A 401 there is `ErrCartTokenRefused`.

| Call | Sends the cart token |
|---|---|
| The shipping reads (`/shipping/options`, BOX NOW's nearest lockers) | Yes, so that the shopper's own cart is judged for size |
| `LookupOrder` | Yes, so that a signed-in shopper opens their own orders without an email |
| Stock, payment and every other order call | Never |

## `ResolveTenant`

- It also says whether Django recognised the internal token. Django adds `acpBearerToken`, possibly empty, only
  then. So the presence of that key is the answer (`tenantResolve`). Keep it out of `TenantConfig`.
- A missing or null `aiProfile` means that the store has no AI profile.

## How to add a Django call

1. Add a `Client` method that goes through `c.get` or `c.send`.
2. Give it a minimal DTO in camelCase. Decode money as `json.Number`.
3. Record a response under `testdata/fixtures/django/`, with a test that decodes it.
4. Add the call and its credential to the registry in `internal/django/contract_test.go`.
5. Generate the contract again, and commit it:
   `go test ./internal/django -run TestDjangoConsumerContract -update`.

`TestDjangoContractCoversEveryCall`, `TestDjangoConsumerContract` and the "API contract" workflow fail when a
step is skipped.
