# Failure flows and expected behaviour

Expected refusals, error shapes, and deliberate protocol behaviours across MCP, UCP, and ACP. Run failure probes on the **local** Docker stack only: they log warnings and errors on purpose, which would block `promote.py production`.

## Wrong tenant and surface isolation

| Case | Expected answer |
|---|---|
| Unknown `Host` on `/mcp`, `/.well-known/ucp`, `/acp`, `/feeds` | `404` on all four; on `/acp`, the spec's `Error` object with code `not_found`. |
| Spoofed `X-Forwarded-Host` | Ignored: the real `Host` header decides the tenant. |
| One store's ACP token on another store | `401`. |
| One store's checkout ID on another store | Missing-session answer ("that checkout no longer exists here"), warning that an order may exist and how to check, never only "start a new one". ACP: `404 not_found` with the same guidance. |
| UCP checkout ID on an ACP route, or ACP session ID on a UCP tool | Same missing-session answer: a session answers only on the surface that created it, and is neither written nor locked (`internal/integration/checkout_surface_test.go`). |
| Cart and catalogue off | Only order tools (`get_order`, `get_store_policies`, `track_order`, plus `my_orders` if customer accounts are on); `404` on UCP, ACP (`Error` `not_found`), and feeds. |
| Any `/acp/*` answer before the ACP handler (503, 429 with `Retry-After`, panic 500, mux 404/405 with `Allow`) | Spec `Error` (`type`, `code`, `message`) as `application/json`, preserving status, `Retry-After`, and `Allow` (`TestACPAnswersBeforeTheHandlerAreSpecErrors` in `internal/server`). |

## Stock and pre-cart lookups

| Case | Expected answer |
|---|---|
| `add_to_cart`, UCP create, or ACP create on an out-of-stock product | Refused: `insufficient_stock`, in the store's words. |
| Quantity above 999 | Refused: `quantity_too_large`. |
| Stock runs out between ready and complete (UCP) | Refused naming the product. Session stays `ready_for_complete`; a retry with a new key succeeds once stock returns. |
| Stock runs out between ready and complete (ACP) | `400 out_of_stock` naming the product. |
| Create or update refused at a pre-cart lookup (region, payment, non-numeric item ID) | Refused before writing the cart (a numeric ID for a missing product is refused by Django when adding lines). Create leaves no guest cart; update leaves cart and session untouched (`TestRefusedPaymentLeavesTheCartAlone`, `TestRegionLookupFailureLeavesTheCartAlone`, `TestARefusedACPCallLeavesTheCartAlone`). |

## Idempotency

Full case table and test mapping: [idempotency.md](../idempotency.md).

| Case | Expected answer |
|---|---|
| UCP complete or cancel with no key | Refused: `meta.idempotency-key is required`. |
| UCP complete or cancel with key outside 1–255 visible ASCII characters (longer, space, non-ASCII) | Refused naming the rule; nothing read or written (`ucp_idempotency_key_test.go`). |
| UCP complete or cancel repeated with same key and arguments | Original answer (including refusals) replayed for 24 hours; no side effects. |
| UCP complete or cancel with used key and different arguments | JSON-RPC error `-32000`, `data.code: idempotency_conflict`; nothing done. |
| UCP complete or cancel answered `conflict`, `order_outcome_unknown`, `payment_link_failed`, `unavailable`, or `throttled` | Key is freed; retry the same call with the same key. Exception: `unavailable` saying checkout records did not confirm why ([idempotency.md](../idempotency.md) row 5), where the key may hold the refusal or stay in flight until its claim ends. |
| UCP complete again with a new key after completion | Same order, no second order. |
| ACP POST with no key (even on completed, canceled, or in-progress sessions) | `400 idempotency_key_required` (checked before loading the session). |
| ACP POST with key longer than 255 characters | `400 invalid` at `Idempotency-Key`; no Redis key built. ACP accepts any opaque string up to 255 characters (UCP restricts to visible ASCII via `checkout.ValidIdempotencyKey`). |
| ACP create, update, complete, or cancel replayed with same key and semantically equivalent body (`1.0` == `1`, reordered keys) | Original status and body byte-for-byte with `Idempotent-Replayed: true`, without taking the session lock. Kept 24 hours (survives session expiry on create). |
| ACP same key, different body (`null` vs omitted counts as different) | `422 idempotency_conflict`. |
| ACP POST refused (400, 404, 405) | Message ends with the 24-hour retention notice; key keeps and replays the refusal (including `Allow`) even after the cause clears (`TestAnACPRefusalIsReplayedAfterItsCauseIsGone`). |
| ACP POST answered 409 `idempotency_in_flight`, 429, or 5xx | Key is freed. Complete `502 order_outcome_unknown` retried with the same key resumes completion ([operations.md](operations.md#a-checkout-stuck-in-progress)). Exception: `500 order_placed` for an unsaved session is kept and replayed. |
| ACP update or cancel saved, then answered 5xx (render failed), retried with same key | `200` with the session without re-saving (matched via `Session.AppliedBy`). A cancel whose Redis reply was lost is answered `200`, never `405`. |
| Concurrent call while another holds the session lock | ACP: `409 idempotency_in_flight` with `Retry-After`. UCP: `conflict`. |
| Call whose session was modified by another request while running (past lock) | Nothing written, no order sent. ACP: `409 idempotency_in_flight` with `Retry-After: 2`. UCP: `conflict` ("changed by another request"). (`completion_fence_test.go`). |
| Two concurrent completes (same key or different keys) | One order; loser gets conflict/409, then the placed session on retry. |
| ACP create that outlived its key claim while another create took the key | `409 idempotency_in_flight`; its session is discarded and retry returns the other create's response. |

## One checkout per cart

A cart may hold at most one live checkout, because Django keeps the cart of an order awaiting online payment. The holding session ID is stored in `ag:{schema}:checkoutcart:{cartId}` alongside the session. Covered by `internal/integration/checkout_cart_test.go` and `internal/realstack/cart_checkout_test.go`.

| `create_checkout` with `cart_id`, by current cart holder | Expected answer |
|---|---|
| None, completed, or canceled | New checkout takes the cart (if Django already deleted a completed guest cart, returns `not_found` below). |
| Session unreadable by this release (another key version during rollout, or lost in Redis) | `conflict`: "held by a checkout whose records this server cannot read, so an order may exist", with guidance to check before starting another. Record holds the cart until its TTL ends (30 min open, up to 24 h otherwise). |
| Cart no longer served by Django (ordered on storefront, merged on sign-in, or never created) | `not_found`: warns an order may exist and to check with the shopper before calling `create_cart`. Nothing stored. A Django outage returns `unavailable`, never `not_found`. |
| Open UCP checkout | Old checkout is canceled and the new one takes the cart (newest create wins). A create refused at lookup (region, payment) cancels nothing. Discount codes apply only after taking the cart; a failure after taking the cart discards the new checkout while the old one stays canceled. |
| Open UCP checkout currently being updated or completed | Not canceled underneath; retries up to 3 times, then returns `conflict` ("another request is at work on this cart's checkout"). |
| Open ACP session | `conflict`: "started outside this server"; ACP session untouched (an ACP session whose unpaid order Django canceled is canceled like a UCP one). |
| Order in progress or unconfirmed | `conflict`: "an order exists or may", with check guidance; nothing written. |
| Order awaiting payment (`requires_escalation`) | Reads order from Django. Still unpaid: `conflict` ("placed an order, which awaits its payment"). Canceled by Django: old checkout canceled, new checkout takes cart. Unreadable: `unavailable`. Missing in Django: refused as unpaid. |
| Concurrent creates on the same cart | At most one non-canceled checkout survives; a create seeing 3 holder changes returns `conflict`. |
| Non-UUID `cart_id` | Refused: `cart_id is not a cart id`. Any UUID spelling maps to the same cart. |

No refusal ever exposes another checkout ID or order ID. A brand-new cart created by Django (`line_items` / ACP create) that unexpectedly already has a cart record fails closed with UCP `unavailable` / ACP `503` and logs `"a cart just made is already in a checkout"`.

### Unpaid order already on the cart (`cart_has_unpaid_order`)

If the cart record was lost (Redis flush/restore) or a shopper placed an unpaid hosted-payment order on the storefront via `continue_url`, Django rejects a second agent order with `400 cart_has_unpaid_order`:

- **UCP `complete_checkout`:** returns the checkout (`incomplete`) with `cart_has_unpaid_order` first, Django's message, and guidance not to start another checkout; counted as `refused`.
- **ACP complete:** `400 invalid_request` with code `cart_has_unpaid_order` and the same guidance.
- **Next step:** no order is placed, the checkout stays `ready_for_complete`, and the key keeps the refusal. Once the earlier order is paid, Django empties the cart (`cart_empty`); once it is canceled unpaid, a complete with a new key places this checkout's order.

## Invalid input

| Case | Expected answer |
|---|---|
| Quantity `0` or `-3` on `add_to_cart`, UCP, or ACP | Refused (on `add_to_cart`, by Django). Omitted quantity defaults to `1` on `add_to_cart` and ACP, and is rejected by schema on UCP. |
| Unknown product, missing argument, unknown tool | Clear refusal each time. |
| Malformed JSON | `400`. |
| Unknown cart or non-UUID cart ID | `"the shopper's cart could not be reached"`. |
| Create with unsellable, out-of-stock, or missing product | UCP: error response, one message per product. ACP: `400` at `$.line_items` naming each. |
| Update with unsellable, out-of-stock, or missing product | Checkout unchanged with one message per product: UCP `incomplete`, ACP `200 not_ready_for_payment`. |
| ACP create with no line items | `400 missing` at `$.line_items`. |
| Checkout with empty cart (ACP update `line_items: []`, UCP create on empty cart, shopper emptied cart) | UCP `incomplete`, ACP `not_ready_for_payment`, both with `missing` at `$.line_items`. Complete places nothing. |
| Overlong buyer/address text or more than 10 discount codes | UCP: `invalid` naming member. ACP: `400 invalid` at member (on update, session with message). Nothing stored ([redis-room.md](../redis-room.md)). |
| UCP create or growing update with no Redis room | Tool error `throttled` with `retryAfterSeconds`. Nothing written; existing checkouts can still be read, completed, and canceled ([redis-room.md](../redis-room.md)). |
| ACP wrong currency (e.g. `USD` on a `EUR` store) | `400 invalid` at `$.currency` (`"This store sells in EUR."`). |
| ACP complete on an unready session | `400 missing`. |
| Tokenized card on ACP or UCP | Refused; no card data is accepted. |
| Invalid region for the country | Stays incomplete and lists valid region codes. |

## UCP negotiation

| Case | Expected answer |
|---|---|
| Missing `meta` or empty profile | Refused. |
| Profile not a URL, or 404 | JSON-RPC `-32001` `"UCP discovery failed"`. |
| Unsupported protocol version | JSON-RPC `-32001` `"Protocol version not supported"`. |
| No shared capability | `capabilities_incompatible` in result. |
| `pay_way_id` without the extension negotiated | Refused, never ignored. |

## After the end, mid-checkout edits, and lifetimes

| Case | Expected answer |
|---|---|
| Update or cancel a completed or `requires_escalation` checkout | Refused naming the order (a buyer could still pay a hosted checkout if it read canceled). ACP never reaches `requires_escalation`. |
| Update, complete, or cancel while order is being placed | UCP: `conflict` (`recoverable`); update/cancel returns `complete_in_progress` checkout, complete returns error response. ACP: `409 idempotency_in_flight` with `Retry-After`. |
| Complete after in-progress window lapses, or on `"unconfirmed":true` | Gateway resends order with the checkout ID; Django returns the existing order, places it, or refuses it (`TestAnUnconfirmedOrderIsAnsweredAsOne`, `TestResumeEndsAnUnconfirmedCheckoutWithItsOneOrder`). |
| Update/cancel while unconfirmed, or complete still unanswered | UCP: `order_outcome_unknown` with retry guidance and wait. ACP: `502 order_outcome_unknown` with `Retry-After`. |
| Read (`get_checkout`, ACP GET) while in progress or unconfirmed | Renders `complete_in_progress` with no cart link while the cart still reads; returns the `order_outcome_unknown` / conflict answer once the cart is gone. |
| Call on an in-progress session whose order was placed but session save failed | UCP: names `orderUuid` for `track_order`. ACP: `500 order_placed` naming the order. Order is recorded in `…:order` and reconciled by the next order event. |
| Complete or update a canceled checkout | Complete: UCP `"is canceled and cannot be completed"`, ACP `405`. Update: UCP `checkout_closed` (`unrecoverable`), ACP `405 conflict` with `Allow: GET, HEAD`. |
| Cancel an ACP session twice | `405`. |
| Open checkout whose cart vanished (storefront order or sign-in merge) | UCP error response `not_found`, ACP `404 not_found`, warning an order may exist. |
| Call that outlived its lock while another request saved the session | Answered from stored state, never from stale snapshot or Django's post-order cart errors. An update outliving its lock before its first cart write writes nothing (`checkout_snapshot_test.go`, `checkout_truth_test.go`, `checkout_after_order_test.go`). |
| Complete whose cart changed since last shown | Nothing placed (Django rejects `expectedCartDigest`). UCP: `incomplete` with `cart_changed` and current cart; ACP: `400 cart_changed` (`checkout_quote_test.go`). |
| Complete whose terms or privacy policy changed since first linked | Nothing placed (Django `409 legal_document_changed`). UCP: `incomplete` with `legal_document_changed` and new links; ACP: `400 legal_document_changed` (`checkout_legal_test.go`, `TestTermsEditedAfterTheCheckoutLinkedThemAreNotAccepted`). |
| Complete after `legal_document_changed` without reading again | Same key: replayed refusal. New key on UCP: places order under the newly linked versions (unless the refusal showed no checkout, e.g. render failure/`throttled`/`unavailable`, which returns `missing`). New key on ACP: `400 missing` until a read stores the new links. |
| Missing terms or privacy policy in checkout's language | Open checkout: UCP `incomplete` (`legal_document_unavailable`, `unrecoverable`), ACP `not_ready_for_payment` (`unsupported`, no `resolution`); one error per missing text. Complete: nothing placed (`legal_document_unavailable`). Tell the buyer to contact the store and re-read once published (`checkout_legal_test.go`). |
| Redis unavailable when marking session in progress | No order sent. UCP `unavailable`, ACP `503 unavailable`; key is freed. |
| ACP create whose idempotency record could not be written | `503 unavailable`, session not returned. |

### Session lifetimes and `expires_at`

- **24 hours:** sessions that may have an order — `completed` or `requires_escalation` (24 hours from placement), and `"unconfirmed":true` (24 hours from when unconfirmed was stored).
- **30 minutes from last save:** open checkouts, checkouts canceled without an order, and sessions merely marked `complete_in_progress`.
- **`expires_at`:** present on every UCP and ACP checkout response and never moves earlier than a value already sent. For `requires_escalation`, it is Django's `paymentDecidedBy` (or the 24-hour session end when no sweep will decide it); sessions stay in Redis until `expires_at` if that is later than 24 hours.
- **Live reconciliation on `requires_escalation`:** every read checks the order in Django (canceled → `canceled`, paid → `completed`), and order events do the same. Expired payment links are not replaced; the checkout points to the order, which Django cancels by `expires_at`.
- **Missing checkout ID:** UCP returns the spec error response (`ucp.status: error`, `not_found`, `unrecoverable`).

## Behaviour to know

Deliberate behaviours checked against the code:

- **UCP cancel of a canceled checkout** returns `checkout_closed` inside the canceled checkout. Replaying the same cancel with the same key returns the original canceled checkout.
- **Unknown `pay_way_id`** is accepted on `update_checkout` and refused on `complete_checkout` (no order is placed).
- **Unknown JSON-RPC method** returns plain HTTP `400` (from the MCP SDK), not `-32601`.
- **Guest-order UUID expiry (`GUEST_ORDER_ACCESS_DAYS`) or claimed order:** `track_order` returns "no order can be opened" (identical to an unknown ID). `get_order` **still reads the order for the platform that placed it**, because the gateway reads it via its internal secret (`TestAgedOrderStaysReadableToThePlatformThatPlacedIt` in `internal/realstack/flows_test.go`).
- **`track_order` by order number** requires the order's email within `GUEST_ORDER_ACCESS_DAYS` (`POST /order/lookup`). In storefront chat, a signed-in shopper's cart token opens their own orders by number alone. Wrong email, unknown number, and expired order return the same message.
- **€0 shipping row** stays on a placed checkout to match what the buyer approved; `get_order` omits it.
- **ACP `quantity`** is accepted on request items (default `1` if omitted), even though the ACP spec omits it.
- **OAuth challenge scopes** request all account scopes at once because tokens are opaque to the gateway; shoppers can narrow scopes on the consent screen.
- **Line item IDs change on completion:** cart item IDs before placement, product IDs afterwards (matching `get_order`, since cart items no longer exist).
- **UCP refusals are results (`isError: false`), not tool errors.** Refused updates, completes, and cancels return the stored checkout (`incomplete` while open) with the refusal first in `messages`. Other refusals—and a retryable complete refusal (e.g. `conflict`) on an open checkout—return the spec error response (`ucp.status: error`) so an unshown total is never stored. Tool errors are reserved for outages, throttles, auth, and pre-negotiation validation. Both log and record the refusal code in `gateway_tool_calls_total`.
- **Cart line replacement is atomic** (`PUT /cart/item`): a refused list changes nothing and names every refused product; `cart_line_limit` states the store's limit. Replacing a full cart's items needs no extra headroom.
- **Partial update failures:** discount codes and session state are saved after cart lines. If a later write fails, the cart may hold the new lines while the session keeps its previous buyer/delivery/payment; the next full-state update reconciles it, and reads always render the real cart.
- **UCP `update_checkout` is a full replacement:** it removes any item not listed, including items the shopper added on the storefront in between. Orders are placed only from the cart the checkout showed.
- **Nullable JSON Schema types** (`type: ["null", "array"]`): MCP Inspector `--strict` warns on these, but they are valid JSON Schema and clients accept them.
- **Unconfirmed order read:** while `complete_in_progress` has no order ID, reads fail once the cart is gone, which safely prevents a second order. A caller hanging up during `complete` does not cause this: the gateway finishes waiting for Django without the caller, saves the placed checkout, and replays it on retry with the same key.
