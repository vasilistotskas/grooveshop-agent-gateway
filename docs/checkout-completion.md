# Checkout completion: how one order is placed

What happens between a platform's "complete" and a stored order, and what the gateway does when Django or
Redis does not answer. Read it before you change `Flow.Complete`, `Flow.Resume`, the lifetime of a session
or how an order event is applied.

The short rules are in `.claude/rules/checkout.md`. Totals are in
[checkout-pricing.md](checkout-pricing.md), the cart in [checkout-cart.md](checkout-cart.md).

| File | Holds |
|---|---|
| `internal/checkout/flow.go` | Admit, place, retry, resume, the payment link, order events |
| `internal/checkout/session.go` | States, lifetimes, `ExpiresAt`, `FollowOrder` |
| `internal/checkout/store.go` | The compare-and-set save, locks, the order link |
| `internal/checkout/claim.go` | The Redis claim behind locks and idempotency keys |
| `internal/server/internalapi.go` | The route Django sends order events to |

## The steps of a completion

1. The handler stores what the call itself submitted, for an open session only. So a refused call keeps the
   buyer's latest choice.
2. `Flow.admit` checks the session: its state, the quote, what it showed, the pay way. Then it reserves the
   stock. Nothing is stored for a session that is refused here.
3. `Flow.run` saves the session as `complete_in_progress`. This save is the fence: one completion passes it.
4. From here on the completion no longer depends on its caller.
5. `Flow.place` sends `POST /order`, records the order link, and opens the payment page of an online order.
6. The session is saved as the order left it: placed, ready again after a refusal, or unconfirmed.
7. The handler maps the result to an answer and settles the idempotency key by it.

What step 1 stores:

- On ACP, the buyer.
- On UCP, the payment method that a complete names first, for a checkout that holds none, when it leaves the
  total as the checkout showed it. Any other change of method is refused and stores nothing
  ([ucp-checkout.md](ucp-checkout.md#complete_checkout-is-a-command)).

After step 6 a handler never saves the session again. It settles its key on a context that the caller cannot
cancel, bounded by the Django client's timeout.

## When the caller leaves

Django has the order whether or not the caller is still there. So the completion finishes on its own.

- Before step 3 it runs on the caller's context. A call whose context has ended places no order.
- From step 3 it is detached (`context.WithoutCancel`), with a budget of `completionSteps`, three upstream
  timeouts.
- After a placed order, a call whose context has ended is answered "order placed, read it again" without
  the upstream read, with one info log line.

A caller's context ends in two ways:

| Cause | Applies to |
|---|---|
| The platform disconnects | Every ACP request. An MCP tool only when its client speaks protocol 2026-07-28 or later (`PropagateRequestCancellation`) |
| The server cuts its requests at the end of the shutdown drain | Every surface and protocol, an MCP tool through `mcptool.Add` |

- No completion detaches after the cut.
- The process does not exit under one. The final window of the shutdown holds `checkout.CompletionTail`: the
  budget, then the key settle and the lock release (`.claude/rules/shutdown.md`).
- Count a step added there in `settleSteps`, or the shutdown window does not hold it.

`Flow.Complete` returns a `checkout.Placement`: `OrderMayExist` or `NothingPlaced`. `OrderMayExist` is the
zero value, so a forgotten value never reads as "nothing happened".

## When Redis fails a save

| Save | What the completion does |
|---|---|
| In progress, one failure | Sends the same write again. A first one that was stored and only lost its reply is recognised by its revision |
| In progress, both fail | Reads the session once (`Store.wasStored`). With this write's revision in it, the order is placed. Otherwise, or if the read fails, `NothingPlaced` |
| After the order, one failure | Sends the same write again |
| After the order, both fail | `ErrSessionNotSaved`, and the key keeps the answer. The order exists |

- All of this stays inside the completion's budget. A read that starts just before the budget ends fails
  there, and sends no order.
- A save that Redis failed is `ErrUnavailable`: "the checkout records are unavailable"
  (`errCheckoutUnavailable`, ACP 503). Never answer it with Django's wording.

## When another request stored the session first

`ErrSessionChanged` means that nothing was stored in the session and no order was sent. The caller sends the
request again and reads the session as it is then.

| Surface | Answer |
|---|---|
| ACP | 409 `idempotency_in_flight` with `Retry-After: 2` |
| UCP | A `conflict` refusal (`errCheckoutChanged`) |
| An order event | 503 |

- It does not mean that nothing happened. An update has written its lines and coupon to Django's cart by
  then, so UCP adds `checkoutNotUpdated` to that answer.
- `ErrSessionNotSaved` never wraps `ErrSessionChanged`, which would tell the caller to send the request
  again while an order exists.

A completion's **last** save can lose only to one of these: an order event, a read that stored what the order
said, or a completion that resumed this one early. `Flow.saveOverEvent` then settles it:

- It stores its own outcome over the event's, and keeps `completed` if the event said that the order is paid.
- A completion whose order went unanswered knows no order. It leaves a stored session that names one as it
  is, and answers with that session. While that session is still in progress, the answer stays "unknown".

## Sending the order again within one completion

`Flow.createOrder` sends the order again while Django leaves the outcome unknown: a dropped connection, a 5xx.

- It sends at most `ORDER_CREATE_ATTEMPTS` times, `ORDER_CREATE_RETRY_DELAY` apart. The maximum is 5,
  because Django allows 10 order creations a minute for one cart.
- All sends share the order's one upstream timeout. So the budget, the lock and the shutdown window do not
  grow. A send that timed out is not repeated here: the next complete resumes it.
- Every order names its session (`django.OrderCreate.AgentCheckout`). Django believes it only beside the
  internal secret, and keeps one order per agent checkout. A repeat is answered 201 with the order that the
  checkout placed, before Django judges anything else.
- Django's answer names the checkout too. One that does not is logged at error, because a repeat of that
  store's orders would order twice.

| Django's answer | First send | A repeated send, or any send of a resume |
|---|---|---|
| A refusal from its view | Refused, never sent again | Refused, never sent again |
| 429, 401 or 403 | Refused | `ErrOrderOutcomeUnknown`, not sent again in this step |
| The gateway did not send it, for a text past its length | Refused | `ErrOrderOutcomeUnknown` |

The last two rows come before Django's view looks for the checkout's order (`beforeTheView`). So they say
nothing about an order that an earlier send may have placed.

## Resume a completion that never ended

A session can stay in `complete_in_progress`: its order went unanswered, or its pod died. Both surfaces ask
`Flow.Resumable` before they answer a session that is not open.

- A session is "in flight" until `Flow.CompletionDeadline`: one completion budget after the save that marked
  it. One stored unconfirmed (`Session.Unconfirmed`) is past it at once.
- After the deadline, a complete resumes it (`Flow.Resume`), from the in-progress save on. That save is the
  fence again, so one of several callers sends the order.
- It judges and reads nothing first. The order may exist, its cart gone with it, and its pay way switched
  off since. The order that Django answers says how it is paid.
- The outcome is stored like any completion's: placed, ready again, or unconfirmed again.
- An online order answered to a repeat may be an old one. `Flow.follow` takes it as it stands: paid
  completes the checkout, canceled cancels it. It gets a payment link only where `ResumePayment` would mint
  one.
- Update, cancel and a read past the deadline say that the store has not confirmed the order, and that
  completing again asks it: ACP 502 `order_outcome_unknown` with `Retry-After`, UCP `errOutcomeUnknown`. A
  read whose render fails says so too.
- "Unknown" frees the key that got it. The same call with the same key resumes, as UCP requires: "MUST NOT
  use a new idempotency key for that retry".
- A pod whose clock runs ahead can resume while the first completion still runs. Django then answers both
  with the one order, and the compare-and-set orders the two saves.

What an operator can do is in [runbook/operations.md](runbook/operations.md), "A checkout stuck in
progress".

## How long a session is kept

| Session | Kept |
|---|---|
| Open, or canceled without an order | 30 minutes after its last save (`activeTTL`) |
| Only marked in progress | 30 minutes |
| Its order unanswered (`Unconfirmed`) | 24 hours after that save (`terminalTTL`) |
| Its order placed | 24 hours after `PlacedAt`, however often it is read |
| Any, when its published `ExpiresAt` is later | Until `ExpiresAt` |

- A session only marked in progress keeps the short time because nothing may have been sent yet. If Django
  refused the order and Redis failed both saves, the session must not say "an order may exist" for a day.
- The price is the other outcomes of that failure. An order placed or unanswered is then answered from its
  session for half an hour, and as a missing session after. Within that half hour a complete resumes it.
- The same cancel sent again is answered by its key for 24 hours, even after the session has ended.

## `expires_at`

Every UCP and ACP answer publishes `Session.ExpiresAt` as `expires_at`. A platform stops polling at it.

- It never moves earlier than a value already published, and the session is readable until then.
- Each save sets it to the session's own end (`Session.expire`).
- A checkout awaiting its payment takes it from its order's `paymentDecidedBy`, when Django's sweep will have
  decided the order (`Session.AwaitDecision`). Without one, it is the session's end. The gateway holds no
  payment window, grace or sweep number of its own.
- The UCP render of a placed checkout reads its order and takes status and expiry from it. It stores what
  changed before it answers (`rendered`), because a checkout publishes only what is stored. One stored
  meanwhile is read and rendered once more. One whose state cannot be stored is `order_placed`
  (`unrenderedErr`).
- ACP has no checkout awaiting a payment.

## One payment link

- An expired payment link is never replaced. `Flow.ResumePayment` mints only the first link.
- It reads the order first. It mints a link only while the order's payment hold is ahead and the checkout
  does not tell the buyer to wait for the store.

| `ResumePayment` finds | Error | Answer |
|---|---|---|
| A payment being processed, a charge in review, or no hold | `ErrPaymentAwaitsStore` | The checkout, which says what it waits for |
| The hold has passed, or Django answers `payment_window_expired` or `order_not_payable` | `ErrPaymentWindowClosed`, final for that order | UCP `checkout_closed` |

- A link minted while a read stored the checkout is saved over that read (`keepLink`). Otherwise the next
  complete would mint another.

## Order events

Django sends an event when an order changes. `Flow.ApplyOrderEvent` applies it to the session that the
order's link names.

| The session | What the event does |
|---|---|
| Not stored | Nothing. A session ends long before its order stops changing |
| Terminal: completed or canceled | Nothing. One completed at placement stays so when staff cancel the order |
| Names no order | Records the order, read from Django by the event's own uuid: its id, and its creation time, from which the session's day counts |
| Awaiting its payment | `canceled` with its order, even if it was paid after the cancel, because the store refunds it. Else `completed` once charged |
| In progress, its order paid and not canceled | `completed` |

- `Session.FollowOrder` sets the status, for events and for reads alike.
- An order that Django no longer has is logged at warn and answered 204. The session stays as it is: a
  session is never completed without its order.
- An event is a snapshot, and the states it moves a session to are final. So a late one, or one out of
  order, is still true.
- It takes no session lock. Its save is the compare-and-set. A lost one is 503 with a short `Retry-After`, so
  Django's outbox sends the event again after its shortest wait, not after its usual backoff.

`Store.IndexOrder` records a placed order twice, as soon as Django returns it:

| Key | For |
|---|---|
| `ag:{schema}:orderlink:{uuid}`, kept a year | Order events, webhooks and `get_order`, which outlive the session |
| `ag:{schema}:cs:v10:{id}:order`, kept a day | Calls on a session whose last save failed. `Flow.PlacedOrder` reads it, and the call is answered with the order (`placedUnsavedErr`, `writePlacedUnsaved`). Redis can lose it to a flush or a restore |
