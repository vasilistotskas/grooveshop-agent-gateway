# Failure flows: what a wrong call must answer

What MCP, UCP and ACP answer when something is wrong, for checking by hand and for judging a report from a
platform. Run these probes on the **local** Docker stack only ([setup.md](setup.md#local-docker)). They log
warnings and errors on purpose, which would block a production deploy.

Each rule's reason is in the page that owns it:

| Subject | Page |
|---|---|
| Repeated calls and keys | [idempotency.md](../idempotency.md) |
| Which checkout holds a cart | [checkout-cart.md](../checkout-cart.md) |
| Totals, legal texts, refused deliveries | [checkout-pricing.md](../checkout-pricing.md) |
| Interrupted completions, lifetimes, order events | [checkout-completion.md](../checkout-completion.md) |
| UCP's refusals and payment states | [ucp-checkout.md](../ucp-checkout.md) |

**The missing-session answer**, named below, is UCP `not_found` or ACP 404 `not_found`. It says that an order may
exist and how to check, and never only "start a new one".

## The wrong store or the wrong surface

| Case | Answer |
|---|---|
| An unknown `Host` on `/mcp`, `/.well-known/ucp`, `/acp` or `/feeds` | 404 on all four. On `/acp` it is the spec's `Error`, `not_found` |
| A forged `X-Forwarded-Host` | Ignored. The real `Host` decides |
| One store's ACP token on another store | 401 |
| One store's checkout id on another store | The missing-session answer |
| A UCP checkout's id on ACP, or an ACP session's id on UCP | The missing-session answer. The session is neither written nor locked |
| A store with cart and catalogue off | It lists only `get_order`, `get_store_policies`, `track_order`, and `my_orders` while customer accounts are on. UCP, ACP and the feeds are 404 |
| Anything answered on `/acp/*` before its handler: 503, 429, a panic's 500, the mux's 404 and 405 | The spec's `Error` as JSON, with the same status, `Retry-After` and `Allow` |

## Stock and refused products

| Case | UCP | ACP |
|---|---|---|
| A create with a product the store does not sell, has too few of, or does not have | The error response, one message a product | 400 at `$.line_items`, naming each |
| The same on an update | The checkout as it was, `incomplete`, one message a product | 200, the session `not_ready_for_payment`, one message a product |
| The stock is gone between ready and complete | Refused, naming the product. The checkout stays ready | 400 `out_of_stock`, naming the product |

- `add_to_cart` refuses an out-of-stock product as `insufficient_stock`, and a quantity above 999 as
  `quantity_too_large`, in the store's words.
- After the stock is back, a complete with a **new** key succeeds. The first key keeps its refusal.
- A call refused at a lookup (the region, the payment, an item id that is not a number) writes nothing to the
  cart. A create then leaves no guest cart in Django, and an update leaves cart and session as they were. An id
  that is a number but names no product is refused later, when the line is added.

## Invalid input

| Case | Answer |
|---|---|
| Quantity 0 or -3 | Refused on `add_to_cart`, UCP and ACP. Omitted, it is 1 on `add_to_cart` and ACP, and refused by the schema on UCP |
| An unknown product, a missing argument, an unknown tool | A clear refusal |
| Malformed JSON | 400 |
| An unknown cart, or a cart id that is not a UUID | `/mcp`: `not_found`, and to create a new cart with `create_cart`. The chat: `cart_unreachable`, "the shopper's cart could not be reached" |
| An ACP create without line items | 400 `missing` at `$.line_items` |
| A checkout whose cart is empty | `missing` at `$.line_items`: UCP `incomplete`, ACP `not_ready_for_payment`. A complete orders nothing |
| A text longer than the store takes, or more than 10 discount codes | UCP `invalid`, naming the member. ACP 400 `invalid` at the member, and on an update the session with the message there. Nothing is stored |
| A UCP create, or an update that makes a checkout longer, without room in Redis | The tool error `throttled` with `retryAfterSeconds`. Nothing is written. Open checkouts can still be read, completed and canceled ([redis-room.md](../redis-room.md)) |
| ACP with another currency | 400 `invalid` at `$.currency`: "This store sells in EUR." |
| An ACP complete of a session that is not ready | 400 `missing` |
| A tokenized card, on UCP or ACP | Refused. No card data is accepted |
| A region the country does not have | The checkout stays incomplete and lists the codes |

## Idempotency keys

The full table, with a test for each row, is in [idempotency.md](../idempotency.md). Checked by hand:

| Case | Answer |
|---|---|
| A UCP complete or cancel without a key | "meta.idempotency-key is required" |
| A UCP key that is not 1 to 255 visible ASCII characters | Refused, naming the rule. Nothing is read or written |
| A UCP key used with other arguments | JSON-RPC -32000, `idempotency_conflict` |
| An ACP POST without a key, whatever the session is | 400 `idempotency_key_required` |
| An ACP key longer than 255 characters | 400 `invalid` at `Idempotency-Key` |
| An ACP key used with another body | 422 `idempotency_conflict` |
| The same call again, with the same key | The first answer, a refusal included. ACP sends the same bytes with `Idempotent-Replayed: true` |
| Two completes of one ready checkout at once | One order. The other is a conflict, and sent again gets the placed checkout |

## One checkout per cart

UCP `create_checkout` with a `cart_id`. Every row with its reason is in
[checkout-cart.md](../checkout-cart.md#create_checkout-with-a-cart_id).

| The cart | Answer |
|---|---|
| Is in an open UCP checkout | That checkout is canceled, and the new one holds the cart |
| Is in an open ACP session | `conflict`: "started outside this server". The ACP session is not touched |
| Has an order being placed, or unconfirmed | `conflict`: "an order exists or may" |
| Has an order that awaits its payment | `conflict`: "placed an order, which awaits its payment". Once Django has canceled that order, the new checkout takes the cart |
| Is held by a checkout this server cannot read | `conflict`: "held by a checkout whose records this server cannot read" |
| Is no longer served by Django | `not_found`: an order may exist, ask the shopper first. A Django outage is `unavailable`, never this |
| Is not a UUID | "cart_id is not a cart id" |

A complete that Django refuses as `cart_has_unpaid_order` places nothing, and its checkout stays ready. Once
Django has canceled the earlier order, a complete with a new key places this one. Once the buyer has paid it,
Django empties the cart, and the next complete is refused as `cart_empty`.

## UCP negotiation

| Case | Answer |
|---|---|
| No `meta`, or an empty profile | Refused |
| A profile that is not a URL, or is 404 | JSON-RPC -32001 "UCP discovery failed" |
| A profile of another version | -32001 "Protocol version not supported" |
| A profile that shares no capability | `capabilities_incompatible` in the result |
| `pay_way_id` without its extension negotiated | Refused, never ignored |

## While the order is being placed

| Case | UCP | ACP |
|---|---|---|
| Update or cancel | The checkout as it is, with a recoverable `conflict` | 409 `idempotency_in_flight` with `Retry-After` |
| Another complete | The error response, `conflict` | The same 409 |
| A read | `complete_in_progress`, without a link back to the cart. Once the cart is gone, the answers of this table | The session, in the same way |
| Another request stored the checkout while this one ran | `conflict`: changed by another request. Nothing of this call was stored | 409 with `Retry-After: 2` |

## When the store did not confirm the order

The completion's time is over, or the session is stored unconfirmed.

| Case | Answer |
|---|---|
| A complete | The order is sent again with the checkout's id. Django answers the one order, places it, or refuses it |
| Still no answer, or an update or a cancel | UCP `order_outcome_unknown`: send the same call again, its key included, after the wait. ACP 502 `order_outcome_unknown` with `Retry-After` |
| The order is known, but the session could not be saved | UCP names the `orderUuid` for `track_order`. ACP 500 `order_placed`, naming the order |
| The session could not be marked in progress, because Redis failed | No order is sent. UCP `unavailable`, ACP 503. The key is free |

What an operator can do is in [operations.md](operations.md#a-checkout-stuck-in-progress).

## After the end

| Case | UCP | ACP |
|---|---|---|
| Update or cancel a completed checkout | Refused, naming the order | 405 with `Allow: GET, HEAD` for an update |
| Update or cancel one whose order awaits its payment | Refused, naming the order: the buyer could still pay it | Never happens |
| Complete a canceled checkout | "is canceled and cannot be completed" | 405 |
| Update a canceled checkout | `checkout_closed`, `unrecoverable` | 405 |
| Cancel a canceled checkout with a new key | `checkout_closed`, in the canceled checkout | 405 |
| The cart is gone: an order on the store's site, or a sign-in | The error response `not_found` | 404 `not_found` |
| No session is stored for the id | The missing-session answer | The same |

A call that outlived its lock is answered by what is stored now, never by what it loaded, and never with what
Django said about a cart that the other request emptied.

## When something changed since the checkout was shown

Nothing is placed in any of these cases.

| Changed | UCP | ACP |
|---|---|---|
| The total or the cart | The checkout as it is now, `incomplete`, with `total_changed` or `cart_changed` first | 400 with the code. The next read shows it |
| The terms or the privacy policy | The checkout with the new links, `legal_document_changed` first | 400 `legal_document_changed` |
| The store has no such text in the checkout's language | `legal_document_unavailable`, `unrecoverable`, one error for each missing text, at its link | `not_ready_for_payment` with an `unsupported` error. A complete is 400 `legal_document_unavailable` |

What a complete does next, before any read:

- With the same key it gets that refusal again.
- With a new key on UCP it places the order under what the refusal showed.
- A UCP answer that showed no checkout (`throttled`, `unavailable`, or one that could not be rendered) stored
  nothing. A new key is then `missing` after changed legal texts, and refused again after a changed total or cart.
- With a new key on ACP it is `missing` after changed legal texts, and refused again after a changed total or
  cart, because its 400 showed nothing. Read the session first.

With a legal text missing, tell the buyer to contact the store. Read the same checkout again once the store has
published it, and start no other checkout.

## The tests behind these tables

They are in `internal/integration`, against a fake Django, unless a row says otherwise.

| Subject | Test files |
|---|---|
| The wrong surface | `checkout_surface_test.go`. The answers before the ACP handler: `TestACPAnswersBeforeTheHandlerAreSpecErrors` in `internal/server` |
| Refused before the cart is written | `TestRefusedPaymentLeavesTheCartAlone`, `TestRegionLookupFailureLeavesTheCartAlone`, `TestARefusedACPCallLeavesTheCartAlone` |
| Keys | `idempotency_test.go`, `acp_idempotency_test.go`, `ucp_idempotency_key_test.go` |
| One checkout per cart | `checkout_cart_test.go`, and against a real Django `internal/realstack/cart_checkout_test.go` |
| Interrupted and resumed completions | `completion_fence_test.go`, `checkout_truth_test.go`, `checkout_after_order_test.go`, `checkout_snapshot_test.go` |
| A changed total, cart or legal text | `checkout_quote_test.go`, `checkout_legal_test.go`, and `TestTermsEditedAfterTheCheckoutLinkedThemAreNotAccepted` in `internal/realstack` |
| Lengths and room | `buyer_field_lengths_test.go`, `checkout_room_test.go`, `chat_room_test.go` |

## Behaviour that looks wrong and is right

- **An unknown `pay_way_id` is stored by an update.** The answer then reads `incomplete` with an error at
  `$.payment`, and a complete is refused.
- **An unknown JSON-RPC method is a plain HTTP 400.** That is the MCP SDK's own answer, not -32601.
- **`track_order` stops opening a guest's order** once the order has an owner, or `GUEST_ORDER_ACCESS_DAYS`
  after it. By number it also needs the email the order was placed with. An unknown number, a wrong email and an
  order that is too old all read the same. In the chat, a signed-in shopper's own orders open by number alone.
- **`get_order` still reads such an old order,** for the platform that placed it, because the gateway reads it
  with its own secret (`TestAgedOrderStaysReadableToThePlatformThatPlacedIt`).
- **A placed checkout keeps its delivery row at €0,** to match what the buyer approved. `get_order` leaves it out.
- **ACP accepts `quantity`** on a request's item, which the spec does not have.
- **The sign-in challenge asks for every account scope at once.** Tokens are opaque to the gateway, so it could not
  ask for more later. The shopper can narrow them on the consent screen.
- **Line ids change when a checkout completes.** Before the order they are cart item ids, and after it product ids,
  as in `get_order`, because the cart items no longer exist.
- **A UCP refusal has `isError: false`.** It is a result. The log line and `gateway_tool_calls_total` still carry
  that it was refused.
- **An update can store its lines and nothing else.** The discount codes and the session are written after the
  lines. If one of those fails, the cart holds the new lines while the session keeps its old buyer and delivery.
  The next update corrects it, and a read always shows the real cart.
- **An update removes what the platform did not send,** a product that the shopper added on the store's site
  included.
- **Inspector's `--strict` warns about `["null","array"]`** in input schemas. It is valid JSON Schema. Look again
  only if a client fails on it.
