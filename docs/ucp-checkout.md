# What the UCP checkout tools answer

How a refused call, an update, a complete and an awaiting payment look to a platform. Read it before you
change `internal/mcpsrv/ucp_checkout.go`, `ucp_refusal.go` or `internal/ucp/payload.go`.

Negotiation and requests are in `.claude/rules/ucp.md`, delivery in
[ucp-fulfillment.md](ucp-fulfillment.md), and the placing of the order in
[checkout-completion.md](checkout-completion.md).

## Refusals

Business outcomes come back as a result with `messages`, never as a tool error (`refusalOf`).

### With the checkout

A refused update, complete or cancel is answered with the checkout (`withRefusal`):

- It is the checkout as stored, never the snapshot on which the request was applied.
- The refusal is first among its messages and `recoverable`, except the two named below. An open checkout reads `incomplete`, so that a
  platform reads the messages.
- A call that finds the lock taken reads the checkout without it (`busy`). The spec requires this for an update
  sent while the order is being placed.
- An open checkout whose total changed since cannot be shown then, because only the lock's holder may store
  the new total. The answer is the error response instead.

### Without a checkout

Every other refusal is the spec's error response (`refusedResult`, `ucp.Refused`).

| Severity | When |
|---|---|
| `unrecoverable` | No checkout is stored to go on with: a create, a missing checkout, one whose cart is gone |
| `recoverable` | Any other |

`checkout_closed` (canceled, or its order placed) and `legal_document_unavailable` are `unrecoverable` in
either answer. Nothing a platform sends changes them. Platforms read that severity as "retry with a new
resource", so the text must say what to do instead.

### A refused complete

- It shows its open checkout only once its key keeps the answer, and stores what it shows only after that
  (`refusedToPlace`), because the next order is placed at the total shown.
- A refusal that frees the key, a `conflict`, is the error response while the checkout is open.
- A refusal the key keeps ends by saying that a new attempt takes a new key (`checkout.RefusalKept`). One that
  no attempt can better does not say it.

### Refused lines

- Each refused line is a message of its own.
- Use UCP's standard code where it has one (`out_of_stock`, `item_unavailable`), else the store's.
- The path points at the line of the checkout shown that holds the product, else at `$.line_items`. A path is
  into the response, never into the request.

### What stays a tool error

- `unavailable`, `throttled` and `unauthorized`, with `retryAfterSeconds` where a wait is known.
- What is refused before the platform is negotiated, because an answer declares the negotiated capabilities:
  arguments the schema refuses, a missing profile, a missing or malformed idempotency key.

## `update_checkout` replaces the checkout

The spec has the platform "send the entire checkout resource". It does not say what an omitted member means.
The rule here: **a member that the response renders is replaced. One that it does not render cannot be sent
back, so it is kept when omitted.**

| Member | When omitted |
|---|---|
| `line_items` | Refused: it is required, and replaces the cart's lines |
| `buyer` | No buyer |
| `discounts`, or its `codes`, with the discount extension negotiated | No codes, and the cart's coupon is cleared |
| `fulfillment`, with the fulfillment extension negotiated | No delivery |
| `payment.instruments` and `pay_way_id` | The selection is kept. `payment: {}` names none, so it keeps it too |
| `checkout.context` (where the buyer is) | Kept |
| A member of an extension that was not negotiated | Ignored, and what the checkout holds is kept |

Clearing the coupon is always asked of Django, whatever the checkout submitted, because the removal is
idempotent.

### The held payment method must fit the delivery

Django offers some methods only for some carriers and kinds. An update that names no method checks the held
one against the new delivery (`payWayForDelivery`):

1. Still offered: it is kept.
2. Not offered: it is replaced by the method that settles the same instrument for this delivery.
3. None does: it is dropped, and the checkout asks for a method.

An instrument resolves to the method the checkout holds when that method settles it for the delivery, else to
the first that does (`instrumentPayWay`). So naming the held instrument again is never a change of method.

## `complete_checkout` is a command

It places the checkout as it stands, and never at a total the checkout did not show. The spec requires
`payment` on a complete, so a platform may first name its method there (`completeSession`).

| The complete names | Result |
|---|---|
| The method the checkout holds, or none while it holds one | The order is placed |
| Another method | `payment_method_changed` |
| None, and the checkout holds none | `missing` |
| The checkout's first method, without a fee for this cart | The method is taken and stored, then the order is placed |
| The checkout's first method, with a fee | `payment_fee_added`, naming the fee and the new total |
| A first method the store does not offer for the delivery | `unsupported` |
| A `pay_way_id` the store does not have | `not_found`, judged before the fee |
| A first method whose fee cannot be read | `unavailable`, never "no fee" |

- A refusal here places nothing and stores nothing of the call. The stored checkout keeps its status, and the
  key keeps the refusal. The platform selects the method with `update_checkout`, which shows the new total.
- The fee is the render's own: `checkout.ComputePricing` on the checkout as it would be with the method
  (`firstMethodTaken`). Do not calculate it a second time.
- A first method is stored before the flow, so a complete refused later keeps it.
- A delivery that the store refuses now is named before the method.

### When Django refuses the order

| Code | The answer |
|---|---|
| `total_changed`, `cart_changed` | The checkout with the total and cart now, which is stored |
| `legal_document_changed` | The checkout drops the versions it recorded, and the answer presents, and stores, the texts in force |
| `legal_document_unavailable` | The store has no text in that language. No retry corrects it |

A retry with the same key gets that answer again. A complete with a new key places the order at what the
refusal showed. Why this is safe is in
[checkout-pricing.md](checkout-pricing.md#the-order-is-placed-only-at-what-was-shown).

## `continue_url`

Send it only in `requires_escalation`, where the spec requires it. It is the payment provider's page while its
link can be paid, else the order's page, never the cart's.

- **Not in an open checkout,** although the spec has a SHOULD there. The only page is the cart's claim link,
  and a link handed out outlives the status. Once the order awaits its payment, Django refuses a second order
  from that cart only when an agent places it. So a buyer with the old link could order the cart again.
- Not in `complete_in_progress`, whose order may exist.
- Not in a completed or canceled checkout.

## A checkout that awaits its payment

A `requires_escalation` checkout is rendered from its order (`ucp.awaitingPayment`), with one `error` message.
The conditions are checked in this order:

| Condition | Code | Severity | `continue_url` |
|---|---|---|---|
| The provider is processing a payment | `payment_processing` | `requires_buyer_review` | The order |
| A charge that did not match the total waits for the store (`paymentAwaitsReview`) | `payment_in_review` | `requires_buyer_review` | The order |
| The payment hold has passed (`paymentHoldExpiresAt`) | `payment_link_expired` | `requires_buyer_review` | The order |
| Django holds no payment open | `payment_with_store` | `requires_buyer_review` | The order |
| No link could be created yet | `payment_link_unavailable` | `recoverable`: complete again | The order |
| An attempt failed | `payment_failed` | `requires_buyer_input` | The payment page |
| Otherwise | `payment_required` | `requires_buyer_input` | The payment page |

What the texts must say:

- While a payment is processed or in review: do not pay again. Never say that the shopper owes nothing.
- After the hold has passed: the shopper owes nothing. Promise that the store cancels the order by
  `expires_at` only when Django's sweep will decide it. A store whose sweep is off (`paymentDecidedBy` is
  null) is promised no cancel, here or in `payment_failed`. Its order can still be paid while the hold lasts.
- On the payment page: until when the link can be paid.
- On a canceled order the checkout is `canceled`, with the `info` message `order_canceled`: the shopper owes
  nothing, and a payment that landed after the cancel is refunded. Never say "nothing was charged", because
  Django marks an unconfirmed payment as canceled with its order.

A charged order makes the checkout `completed`. Which link may be created is in
[checkout-completion.md](checkout-completion.md#one-payment-link).

`complete_in_progress` is rendered while the order is being placed. The spec's Actions for that status are not
used, because the one step a buyer takes is the payment page.

## `discounts` in the answer

With the discount extension negotiated:

- `codes` lists first the coupon the cart holds, whoever attached it, then the codes that the store refused
  when they were submitted. So a platform that sends the checkout back keeps exactly them, and one that leaves
  them out clears them.
- A submitted code that the cart no longer holds is not listed. Sent back, it would replace the cart's coupon.
- A placed order lists the codes it was submitted with.
- `applied` comes from Django's amounts per offer. An offer without a `code` is `automatic`. A placed order has
  none, because its discounts are one sum.
- Each refused code is a `warning` with its rejection code, at `$.discounts.codes[i]`
  (`checkout.Rejections`).
