---
paths:
  - "internal/acp/**"
  - "internal/server/**"
---

# ACP (`/acp/*`)

Read this before you change the ACP checkout handler (`internal/acp`), or what answers an `/acp/` path
before it (`internal/server`).

ACP is the REST checkout an agent platform calls for a buyer. Its sessions follow the rules of
[checkout.md](checkout.md), and its keys the table in [docs/idempotency.md](../../docs/idempotency.md).
This file holds what is ACP's own.

| File | Holds |
|---|---|
| `handler.go` | Routes, auth, the key claim, the five endpoints, every error answer |
| `refusal.go` | What the store refuses of a create or an update, in ACP's words |
| `render.go`, `types.go` | The session as the spec has it |

## Every error is the spec's `Error`

- Answer every error on `/acp/*` with `type`, `code` and `message`. Tests check each against the vendored
  schema.
- What answers before the handler has that shape too: the tenant middleware's 404 and 503, the checkout
  gate's 404, the rate limiter's 429, the 500 of `Recover`, and the mux's own 404 and 405. Their status,
  message and headers (`Retry-After`, `Allow`) stay as written.
- `surfaceErrors` mounts `acp.WriteRouteError` on every path under `acp.PathPrefix`, through
  `httpmw.WithErrorWriter`. So `internal/tenant` and `internal/httpmw` never import `internal/acp`.
- Other paths keep `{"error": msg}` and the mux's text. `/mcp` mounts no writer, because the MCP SDK
  answers its own HTTP errors in plain text.
- A store whose checkout is off answers exactly as an unknown `/acp/` path: 404 `not_found`, "not found".
- Map every `checkout` and `django` sentinel on purpose in `completeError`.
  `TestCompleteErrorMapsEverySentinel` walks them.
- A refusal is a 4xx. Never answer an order that exists, or may exist, as a failed order: the platform
  would order again.

| Before any session is read | Answer |
|---|---|
| `API-Version` missing, or not `acp.Version` | 400 `missing_api_version` or `unsupported_api_version`, with `supported_versions` |
| A POST without `Idempotency-Key` | 400 `idempotency_key_required`, whatever the session is |
| A key over 255 characters | 400 `invalid` at `Idempotency-Key`, before a Redis key is built from it |

Any key of 1 to 255 characters is accepted, because the spec makes it opaque.

## What each state of a session answers

| The session | update, cancel | complete |
|---|---|---|
| Open | Applied | Places the order |
| Completed | 405 | 200 with the session |
| Canceled | 405 | 405 |
| Its order is being placed | 409 `idempotency_in_flight` | The same 409 |
| Its order is being placed, and is known (`Flow.PlacedOrder`) | 500 `order_placed`, naming the order | The same 500 until `Flow.CompletionDeadline`, then it resumes |
| Past the deadline, outcome unknown | 502 `order_outcome_unknown` with `Retry-After` | Resumes the completion |
| Not stored, or not ACP's | 404 `not_found` (`msgSessionGone`) | The same 404 |
| Its cart is gone from Django | 404 `not_found` (`msgCartGone`) | The same 404 |

- A 405 always carries `Allow`: `GET, HEAD` for an update, and empty for a cancel and a complete.
- Both 404 texts say that an order may exist. Never answer with only "create another session".
- A complete that resumes sends the order again with the session's id. Django answers the order that the
  session placed, if it placed one. If Django still does not answer, the complete is 502
  `order_outcome_unknown`, which says to complete again.
- A session stored unconfirmed (`Session.Unconfirmed`) is past its deadline from the first call, because
  its completion stored that as it ended.
- 409 always means `idempotency_in_flight` with `Retry-After`. Its causes are a key in use, a session lock
  in use, a session another request stored meanwhile (`ErrSessionChanged`), and an order being placed.
- Every session carries `expires_at`, its own end (`Session.ExpiresAt`). Never send the status `expired`:
  a session past its end is not stored, so it is the 404.

## Idempotency keys

ACP and UCP share one record and one rule (`checkout.Store.TakeKey`). On ACP:

- Every POST claims its key (`claimKey`) before it reads a session or takes its lock. So a replay needs no
  lock.
- The answer is written to a `heldResponse`, and sent only after the key is settled by it (`settle`). So a
  key keeps what was sent.
- The same key with an equivalent body gets a kept answer again: the same status and bytes, with
  `Idempotent-Replayed: true`, for 24 hours, whatever became of the session. An answer that frees its key is not
  repeated: the call runs again ("What a key keeps", below).
- The same key with another body is 422 `idempotency_conflict`.
- Bodies are compared as JSON, decoded and encoded again (`checkout.Fingerprint`):

| Counts as the same body | Counts as another body |
|---|---|
| Another member order; `1.0` for `1` | `null` for an absent member; another array order; an unknown member |

- The body of a cancel is optional. An absent one has a fingerprint of its own.

### What a key keeps

`keptAgainstKey` decides. A kept refusal is replayed even after its cause is gone (stock, missing data). So
it ends by saying that a new attempt takes a new key (`noteKept`, `checkout.RefusalKept`).

| Answer | Key |
|---|---|
| Any final answer, refusals included: 200, 201, 400, 404, 405 with its `Allow` | Kept 24 hours |
| 409 `idempotency_in_flight`, 429, every 5xx but the last row's | Freed: the same request is to be sent again |
| 502 `order_outcome_unknown` | Freed: the same key resumes the completion, which never orders twice |
| 500 `order_placed`, for an order whose session was not saved | **Kept** |

The last row departs from the spec, which caches no 5xx (§6.5). The order exists while the stored session
may not say so, so a retry that ran afresh could be told otherwise. The spec has no answer a server may
keep for "an order exists, do not place another".

### The keys in Redis

- The names are `ag:{schema}:idem:v4:acp:create:{hash of the key}` and
  `ag:{schema}:idem:v4:acp:{update|complete|cancel}:{session}:{hash of the key}`.
- `keyVersion` versions the record and the fingerprint together. A record of another version is a miss, so
  its key runs as after expiry.
- A record holds the answer with the buyer's name, email, phone and address for 24 hours, while an open
  session lives 30 minutes. The spec requires the 24 hours (§6.6). Nothing else reads the record.

### A retry of a change that was already saved

An update and a cancel write their own mark into the session with the save that applies them
(`Session.AppliedBy`, from `KeyedCall.Mark`).

- A retry can run afresh after the change was saved. Either the answer could not be rendered and its 5xx
  freed the key, or the pod died before it settled the key. The retry finds its mark and is answered with
  the session (`alreadyApplied`).
- Without the mark, a repeated cancel would be a 405, kept against the very key that canceled.
- `finish` reads the mark too, for a save that Redis stored while its reply was lost.
- There is one slot. After another key's update, a retry of an earlier update applies again.

## Create

1. Settle every lookup and refusal that needs no cart: item ids, quantities, the currency, text lengths,
   the region, the pay way. Only then create the cart. So a create refused here leaves no cart in Django.
2. Set all lines in one call, then the discount codes.
3. Render the session **before** it is saved. So a create that fails or is refused leaves no session.
4. Save the session, then settle the key.

| When the key is settled | The create |
|---|---|
| The key holds the answer | Answers 201 with the session |
| Another create has the key by now (`ErrClaimLapsed`) | Discards its session and answers 409, because one key answers one session |
| Redis does not say whether the record was written | Answers 503 and hands out no session. It discards none either, because the record may name it. A retry replays it, or creates anew |

An update follows the same order: every lookup and refusal that needs no cart comes before its first cart
write. So a refused update leaves the cart as the stored session knows it.

## Lines, and what the store refuses

- An item without a quantity is one piece.
- `checkout.MergeLines` adds up the lines of one product. It refuses a quantity below 1 and a sum above
  UCP's maximum (`ErrInvalidQuantity`): `invalid` at `$.line_items`.
- An item id that cannot be a product's is `not_found`, before the store is asked.

A refused create is the spec's `Error`. A refused update is the session, because the spec has
`MessageError`, not `Error`, where a valid session can be returned (`refusal.go`).

| The store refuses | On a create | On an update |
|---|---|---|
| How it is answered | 400 | 200 with the stored session, `not_ready_for_payment`, the reasons first among its messages, each `recoverable` |
| Lines | One error at `$.line_items` that names each. It takes their code when they share one, else `invalid` | One message a line: `out_of_stock`, `not_found`, `quantity_exceeded` or `invalid` |
| More products than a cart holds | `cart_line_limit` | `maximum_exceeded`, because the codes of a `MessageError` are a closed list |

- The key keeps the 200 of a refused update, and its last message says so.
- An outage or a throttle is an `Error` on both.
- A refused discount code never fails the request. The session lists it in `discounts.rejected`
  (`checkout.ApplyDiscountCodes`).
- A code longer than any coupon is refused the same way. It is kept cut, one character past a coupon's
  length, so it still matches none.

## Delivery and payment

- `line_one` is the one street line. Send it as `street` with no street number: Django splits it, and
  refuses a line it cannot split. `line_two` is the order's `addressLine2`.
- Delivery options are the quote's (`Pricing.ShippingOptions`): home delivery that the cart fits. ACP offers
  no pickup point.
- Every update that sends an address or selects an option resolves the region again (`applyRegion`,
  `checkout.ResolveRegion`). A region the store does not serve is `missing` at
  `$.fulfillment_details.address.state`, with the choices. A country with no served region is `invalid` at
  `….address.country`.
- A delivery or pay way the store refuses is an `invalid` message at the member to choose again, and the
  session reads `not_ready_for_payment`.
- ACP completes only with a collect-later pay way, such as cash on delivery. The handler chooses it
  (`checkout.OfflinePayWay`) as soon as the delivery is known, so that the total shown includes its fee.
- `Flow.admit` checks the pay way again on the store's answer when the order is placed. It refuses an
  online one as `ErrPaymentMethodUnsupported`, so no ACP session ever awaits a payment.

## A complete that Django refuses

Each of these is a 400 and places nothing. The session stays open, and the key keeps the refusal.

| Code | Cause | What corrects it |
|---|---|---|
| `total_changed` | The total is not the one shown | Read the session, which shows and stores the total now. Then complete with a new key |
| `cart_changed` | The cart is not the one shown, at the same total or not | The same |
| `legal_document_changed` | The terms or the privacy policy changed since the session linked them | The same: the next read links the texts in force. A complete before that read is `missing` (`ErrTermsNotShown`) |
| `legal_document_unavailable` | The store has no such text in the session's language | Nothing the platform sends, and no retry |
| `invalid` at `….address.line_one` or `….address.state` | The store refuses the street line or the region | An update that changes the address. Until then the session reads `not_ready_for_payment` (`Session.DestinationRefused`) |
| `cart_has_unpaid_order` | An earlier order from this cart awaits its payment | That order being canceled unpaid. Do not create another session for the cart |
