---
paths:
  - "internal/checkout/**"
  - "internal/room/**"
  - "internal/acp/**"
  - "internal/mcpsrv/ucp_*.go"
  - "internal/mcpsrv/order.go"
  - "internal/server/internalapi.go"
  - "cmd/gateway/**"
---

# Checkout sessions (UCP and ACP)

Loads when working on a checkout session on either surface, its completion, its order events or the cart it holds. These are the invariants that keep one checkout to one order. The code wins over this page.

- **A checkout no session is stored for is not "nothing happened".**
  The id does not say whether the checkout was never completed, was
  canceled, placed an order and is no longer kept (expiry, a flush or a restore, a
  release that changes the session key), or
  never existed. Every "no session" answer is `mcpsrv.errCheckoutGone`
  (UCP, `not_found`) or `acp.msgSessionGone` (ACP's 404): an order may exist, check
  before starting another checkout, with the order id if the caller
  holds one and the store's order confirmation if not. Never answer a
  missing session with only "start a new one". On UCP that text is the
  spec's error response, as any refusal without a checkout
  is (`ucp.Refused`, `ucp.status: error`, `not_found`, `unrecoverable`, no
  `id`: the schema is closed), whichever step found the session gone
  (`refusedResult`).
- **A checkout session answers only on the surface that created it, and
  one a platform signed the creation of only to that platform.**
  `Session.Serves(checkout.Caller)` decides, on `Session.Protocol` and
  `Session.Platform` (the verified signer of UCP's `create_checkout`,
  empty for an unsigned create, which any caller of its surface
  reaches). A surface reads a session with
  `Store.Load(schema, caller, id)` and locks one with
  `Store.LockSession(schema, caller, id)`. A session the caller may not
  reach is `ErrNotFound` there, so it gets that surface's
  missing-session answer (above). `LockSession` reads the session
  before it writes the lock, which is keyed by the id alone, so a call
  that may not reach it takes no lock. A request that holds a session
  reads it again as its creator (`Store.Current`,
  `Flow.saveOverEvent`). Two readers reach a session
  through a record of the gateway's own, not a caller's id, and read
  either protocol with `Store.LoadAnyProtocol`: an order event, through
  its order link (`Flow.ApplyOrderEvent`), and a cart's holder
  (`Store.HolderOf`). `Store.Lock` reads nothing: it locks a session
  being created (`takeCart`) and a cart's holder being superseded.
  Whether a session takes an update or a cancel is `Session.Open` on
  both surfaces (`acp.refuseChange`, `mcpsrv.closedTo`); each keeps
  its own wording and status codes. A complete of a session that is
  not open is answered before the flow on both (`completeClosed`), so
  `Flow.Complete` only ever sees an open one.
- **A completion finishes without its caller.** `checkout.Flow.Complete`
  runs on the caller's context only until the order is about to be
  created. From the in-progress save on it is detached
  (`context.WithoutCancel`) and bounded by three of the Django client's
  timeouts (`completionSteps`), because Django has the order whether or
  not the caller's context is still live. That context ends when the
  platform disconnects (an ACP request's always; an MCP tool's only for
  a client on protocol 2026-07-28 or later,
  `PropagateRequestCancellation`), and on every surface and protocol
  when the server cuts its requests at the end of the shutdown drain
  (`serve.go`; an MCP tool's through `mcptool.Add`): the same three
  checks cover both. So no completion detaches after the cut. A call
  whose context has ended before the detach places no order; after a
  placed order it is answered "order placed, read it again" without the
  upstream read, with an info log line. The process does not exit under
  one: the shutdown's final window holds `checkout.CompletionTail`, the
  budget and the key settle and lock release after it (`completionTail`,
  `cmd/gateway`). `Flow.Complete` alone stores the session and the order
  link from the in-progress save on, and returns a `checkout.Placement`:
  `OrderMayExist` (the zero value) or `NothingPlaced`. The idempotency
  key follows the answer, on both surfaces (below). A completion refused
  before the in-progress save stores nothing. So the ACP handler and the
  UCP tool store what the call itself submitted before they call it, so
  that a refused call keeps the buyer's latest choice, and only for a
  session that is still open (`Session.Open`): ACP's buyer, and on UCP
  the payment method a complete names first, for a checkout that holds
  none, when it leaves the total as the checkout showed it. A UCP
  complete is a command: one that would change the method the checkout
  holds, or add a fee, is refused, `incomplete`, and stores nothing
  (`.claude/rules/ucp.md`). After the flow they only map the error and
  settle their key by the answer once it is rendered, on a context the
  caller cannot cancel, bounded by the Django client's timeout; neither
  saves the session again.
- **One completion places a session's order, and no guard that expires
  decides which** (#84). Every guard on a checkout expires while its
  holder may still be working, because Django can take longer than any
  of them lasts. So nothing rests on one:
  - **A session is stored by compare-and-set** (`checkout.Store`,
    `saveScript`). Every save gives the session a new random
    `Session.Revision`; `Store.Save` writes only over the revision the
    request loaded, and answers `ErrSessionChanged`, having written
    nothing, when another request stored the session since or it is
    gone. `Store.Create` writes only where no session is. There is no
    unconditional write of a session. The delete of a placed one past
    its lifetime is the save script's own, under the same check.
    `Store.Discard` is the one delete outside it: it removes a session
    its create stored, or may have stored, and gave to nobody (the
    create's key turned out to be another request's, the create could
    not answer, or the store failed the create itself). No caller
    holds its id. A later create can have read it as its cart's
    holder: that create's cancel then loses its compare-and-set, and
    it looks again.
    The revision is random, not a counter or a time: two
    requests that read one state and save in the same clock tick would
    otherwise write the same bytes, and neither could tell its own
    write from the other's.
  - **The in-progress save is the fence.** `Flow.Complete` sends
    `POST /order` only after its save of `complete_in_progress` was
    accepted, so of all the completions that loaded one ready session,
    under any lock or key, one reaches Django. The others return
    `ErrSessionChanged` with `NothingPlaced`. The same check keeps a
    stale snapshot (an update or a cancel that ran past its lock, a
    refused order's reset) from being written over a session that is
    being placed or is placed.
  - **A lost save is answered like a busy session**: ACP 409
    `idempotency_in_flight` with `Retry-After: 2`, UCP
    `errCheckoutChanged` (a `conflict` refusal), the order-event
    push 503. The request is sent again and reads the session as it is
    then. `ErrSessionChanged` means nothing was stored in the session,
    and no order was sent. It does not mean nothing happened: an
    update has written its cart lines and coupon to Django by then, so
    UCP adds `checkoutNotUpdated` to that answer. A completion's last
    save can lose only to an order event, to a read that stored what
    the order said (`rendered`), which move it only to `completed`, or
    to a completion that resumed it early (a reader whose clock runs
    ahead): the completion then stores its outcome over the event's
    (`Flow.saveOverEvent`), keeping `completed` if the event said the
    order is paid. A completion whose order went unanswered knows no
    order, and leaves a stored session that names one as it is. It
    answers with that session, not "unknown", unless it is still in
    progress (the resumed completion has not stored its outcome). A last
    save that still cannot be
    stored, after its order was placed, is `ErrSessionNotSaved` with
    the key spent, and does not wrap `ErrSessionChanged`. A save Redis
    failed is `ErrUnavailable`, answered "the checkout records are
    unavailable" (`errCheckoutUnavailable`, ACP 503), never with
    Django's wording. The in-progress save and the save after the
    order call each get one more attempt when Redis fails them, with
    the same write: a first that was stored and lost only its reply is
    recognised as this call's. When Redis fails both attempts of the
    in-progress save, the completion reads the session once
    (`Store.wasStored`): if it holds the save's revision, which no other
    write can carry, the save is this call's and the order is placed;
    if not, or if the read fails too, `NothingPlaced`. The read ends at
    the completion's budget like every Redis step in it, so one that
    starts just before the budget ends fails there and sends no order.
  - **The lock only orders requests** (`Store.Lock`, `ErrLocked`). It
    lasts `lockSteps` upstream timeouts: what a completion does under
    it when Django answers every call just inside its timeout. A
    request that runs longer loses the lock, never the fence.
  - **A lock and an idempotency key are both a `checkout.Claim`**: a
    key holding `inflight:<the request's token>` until it expires.
    `Settle` and `Release` act only on a key that still holds that
    token (`Settle` also on one nobody holds), so a request that
    outlived its claim never writes or deletes the next holder's. A
    claim lasts one upstream timeout more than the lock. A request
    that lost its claim answers by what it did (the order it placed,
    the session it saved): the session, not the key, tells the next
    holder.
  - **An idempotency key keeps every final answer, a refusal included,
    and is freed by one that asks for the same call again**
    (`internal/checkout/idempotency.go`: `TakeKey`, `HeldKey.Keep`,
    `HeldKey.Free`). One record and one rule for both surfaces, each
    with one mapping of its own answers (`acp.keptAgainstKey`,
    `mcpsrv.nextAfter`). `docs/idempotency.md` is the table of cases,
    each held by a test: change it first, then the code. A key is
    taken before the session is read or locked, and is scoped to the
    caller (surface, signing platform), the operation and, unless a
    platform signed, the session.
  - **What the keys keep for a caller has a limit.** An answer that
    placed no order is counted in the caller's room among the answers
    (`HeldKey.Keep`, `room.Answers`): a pool of its own, because answers
    are kept a day and an open checkout half an hour, so in one pool they
    would hold up new checkouts. One checkout's keys keep `mostKept`
    answers to calls that changed nothing (`HeldKey.KeepUnchanged`). Past
    either (`checkout.ErrNotKept`) a refused complete is `throttled`, its
    key freed and nothing shown (`errNotKept`). It names no wait: an order
    needs no room, and a checkout ends long before the answers do. Every
    other answer, a cancel's included, is given and its key freed. A text of the
    request with no length of its own is quoted in an answer with
    `mcpsrv.quoted`. A kept answer is never
    dropped to make room: its call would run again. An answer that placed
    an order takes no room and waits for none, and neither does ACP's.
  - **A call that could still run never shows an open checkout it was
    refused an order for.** Showing one stores its total, and the next
    order is placed at it: a platform that lost the answer and sent the
    same call again would order at a total nobody saw. So a refused UCP
    complete renders the checkout, keeps that answer against its key, and
    only then stores what it shows (`refusedToPlace`): one write to the
    key, and a failure anywhere before leaves the total last shown. When
    Redis does not confirm the key's write, or another call has the key
    by then, nothing is shown or stored: `unavailable`, and the same call
    again is told (`errRefusalUnsettled`). One whose key is freed shows
    no checkout.
  - go-redis sends a command again when its reply was lost, so each
    script reports its own earlier run as done: a claim finds its own
    token, a save its own revision, a settle the value it wrote.
- **No answer hands out a new checkout while an order for the old one
  may exist.** A session is open (`Session.Open`), canceled, or may
  have an order (`Session.MayHaveOrder`: being placed, awaiting its
  payment, completed). Decide on those, never on `OrderUUID` or one
  status:
  - A session that may have an order takes no update and no cancel, on
    either surface (`acp.refuseChange`, `mcpsrv.closedTo`): neither
    would touch the order.
  - It is kept `terminalTTL` once the stored session says an order
    exists or may (`Session.keptLong`, `Session.keptUntil`): placed, a
    day after `PlacedAt`, or until its `ExpiresAt` if that is later; its order call unanswered (`Session.Unconfirmed`,
    set by `Flow.place`), a day after that save. While it is held a
    caller is told what became of the checkout and a payment event
    finds it; afterwards its id is only "no session" (above). A
    session only marked in progress keeps an open one's half hour, and so
    does one canceled without an order, counted from the cancel: UCP leaves
    it to the business how long a canceled checkout is read. The same
    cancel sent again is answered by its key for 24 hours, whether or not
    the checkout is still held. The
    in-progress mark is written before Django is asked, and the save after the
    answer can fail: a session Django refused the order of must not
    read "an order may exist" for a day because Redis failed twice
    (the second attempt sends the same revision, so a first that was
    stored and lost only its reply counts as this save's). The
    price is the other outcomes of that same failure, and a pod that
    dies in between: an order placed or unanswered is answered from
    its session for half an hour, and as a missing session after. The
    stored value cannot tell them apart, and Django can: within that
    half hour a complete resumes the session (below), and Django
    answers the order it placed, if any.
    `docs/agent-protocols-runbook.md`, "A checkout stuck in progress",
    is the operator's side.
  - A complete of one answers what it is, before any lookup: the
    session when its order is placed (completed, or on UCP awaiting
    payment), in flight while it is being placed, canceled when it
    is. A session being placed is "in flight" only until
    `Flow.CompletionDeadline`, which for one stored unconfirmed is the
    save that said so.
  - **Past that deadline a complete resumes it** (#83; `Flow.Resumable`,
    `Flow.Resume`, called by both surfaces before they answer a session
    that is not open). Django keeps one order per agent checkout: every
    order call names the session (`django.OrderCreate.AgentCheckout`,
    believed beside the internal secret only), and a repeat is answered
    201 with the order the checkout placed, before its view judges
    anything else. So Resume judges and reads nothing again either (the
    order may exist, its cart gone with it, its pay way switched off
    since): it runs the completion from the in-progress save on, as
    Complete does, and the order Django answers says how it is paid
    (`isOnlinePayment`, for Complete too). That save is the fence again,
    so of the calls that loaded one resumable session one sends the
    order. Its outcome is stored as a completion's: placed, ready again
    for a refusal, unconfirmed again for an order still unanswered. An
    online order answered to a repeated send may be one placed earlier,
    so it is followed as it stands (`Flow.follow`: paid completes the
    checkout, canceled cancels it, and a link is minted only where
    `ResumePayment` would mint one), never handed a link blindly. The
    answer "unknown" frees the key that got it, on both surfaces: the
    same call sent again resumes the completion, as UCP requires of a
    retry ("MUST NOT use a new idempotency key for that retry"). A
    reader whose clock runs ahead can resume while the completion still
    runs; the order is then sent twice and Django answers both with the
    one order, and the two saves are ordered by the compare-and-set.
  - **Within one completion the order is sent again while Django
    leaves the outcome unknown** (not `refused`): `Flow.createOrder`,
    up to `OrderRetry.Attempts` sends, `OrderRetry.Delay` apart
    (`ORDER_CREATE_ATTEMPTS`, at most 5 for Django's per-cart budget of
    10 order creations a minute, `ORDER_CREATE_RETRY_DELAY`). All of
    them share the order's one upstream timeout of `completionSteps`,
    so the completion's budget, the lock and the shutdown tail are
    unchanged, and a send that timed out is not followed by another:
    the next complete resumes it. A refusal from Django's view is never
    sent again. A 429, 401 or 403 comes before the view
    (`beforeTheView`: DRF throttles and checks permissions first), so
    it refuses a first send, but to a repeated send (any after the
    first, every send of a Resume) it says nothing about the order: it
    is `ErrOrderOutcomeUnknown`, not sent again within the step. So it is
    for an order the client did not send, for a text past its length.
    Django's answer names its checkout (`django.Order.AgentCheckout`);
    one that does not is logged at error, since a repeat of that
    store's orders would order twice.
  - Update, cancel and a read of a session past the deadline say the
    store has not confirmed the order and that completing the checkout
    again asks it (ACP 502 `order_outcome_unknown` with `Retry-After`,
    UCP `errOutcomeUnknown`, whose text names the wait), and that holds for a
    read whose render fails too (`renderBody`, `checkoutResult`). A UCP
    read that renders says the same in its text (`pending`), beside the
    status. It is offered no link back to its cart.
  - **A handler holds a snapshot, and answers from it only through its
    exit.** Once update, complete or cancel has loaded its session, the
    lock that keeps the snapshot current can lapse, and another request
    may store the session: a complete that places the order, a payment
    event. What Django then says about the cart (it is empty, a line is
    gone, the stock is short) is that request's doing, and the snapshot
    describes a session that no longer exists. So the body of each of
    the three cannot answer by itself. On ACP it has no
    `http.ResponseWriter` and returns an `answer`
    (`updateSession`, `completeSession`, `cancelSession`); on UCP it
    returns a `sessionAnswer`, not the tool's result. Only `finish`
    turns one into a response, so a way out added later is a `return`
    of one too.
    - `fromSnapshot` (UCP also `refusedBy`) is an answer made from the
      loaded session or from what Django said on its behalf: a refusal,
      a render, a retry of a change the session already holds. `finish`
      reads the stored session and gives it only while the revision is
      the loaded one. A refused update (and UCP's refused complete and
      cancel) is answered with that stored session and why, never with
      the snapshot, on which the request may have been applied
      (`.claude/rules/ucp.md`, `.claude/rules/acp.md`). Otherwise the
      request is answered by what is stored, through the function that
      answers that state everywhere else (`completeClosed`,
      `refuseChange`; `closedTo`, `cancelClosed`); "changed by another
      request" for a session still open; the missing-session answer; or
      unavailable when it cannot be read.
    - `afterSave` is the answer of a request whose own save was just
      accepted, which proves its snapshot was the stored session: an
      update or cancel that stored, a completion past the in-progress
      save. It is given as it is. Using it without such a save is the
      one mistake the types do not stop.
    - Create and the reads hold no snapshot across a wait: they answer
      the session as they stored or loaded it then. Answers given
      before a session is loaded (the key, the lock, the tenant) are
      not about it.
        - **An update sets the cart's lines whole or not at all**
      (`SyncCartLines`, Django's `PUT /cart/item`), in one call: a list
      that replaces a full cart's never needs room for both, a refusal
      changes nothing and names every refused line, and it counts once
      against the store's write limit for a cart. The discount codes are
      written after it, so what can still leave a cart that the session
      does not know is an answer that was lost, a not-found (Django gives
      one, too, for a list it had written), or a failure past the lines.
      The list replaces the cart as it is then. UCP has an update do that
      ("a full replacement"); ACP does not say ("Items to update"), and is
      read the same way here. So a product someone else added to the cart since the
      platform read the checkout goes too, and the answer shows the lines
      that are left. The list carries the surface as `attribution`, which Django
      records only for a cart that held no lines: one begun elsewhere
      keeps its source. A create makes its cart first (`GetCart` naming
      none) and then names it: Django throttles a write that names no cart
      by its address, which every buyer of a platform shares.
    - An update reads the stored session once more before its first
      cart write (`Store.Current`), and writes nothing to the cart of a
      session stored since. That is a check, not a fence: Django's cart
      is outside the session's compare-and-set, so a completion can
      start while an update's cart writes are under way. The fence is
      Django's: the completion sends the cart digest its checkout last
      showed, which those writes change, and Django refuses the order
      `cart_changed` (below, "The order is placed only at it").
  - **Order events** (`Flow.ApplyOrderEvent`), by the session the
    order's link leads to:
    - terminal: nothing;
    - naming no order: any event records the order, read from Django
      by the event's own uuid, which the order link vouches is this
      checkout's: its id, and its creation time, from which the
      session's day counts. An order Django no longer has is logged at
      warn and answered 204, and the session is left as it is: a
      session is never completed without its order. The record
      `Flow.place` writes beside the session (`Store.IndexOrder`:
      `ag:{schema}:cs:v10:{id}:order`, the order's uuid) is for calls on
      the session, not events: it can be lost (a flush or a
      restore);
    - the event's order status and payment status set the status
      (`Session.FollowOrder`), as a read does: a checkout awaiting its
      payment is `canceled` with its order (paid after the cancel
      included: the store refunds it), else `completed` once its
      payment is charged; one in progress whose order is paid is
      `completed`. A terminal checkout never moves: one completed at
      placement stays so when staff cancel the order. An event is a
      snapshot Django took, and the states it moves a session to are
      final, so one delivered late or out of order is still true.

    It takes no session lock. Its save is the compare-and-set, and a
    lost one is a 503 that Django's outbox sends again later (its
    backoff starts at ten minutes; `.claude/rules/ucp.md`, order
    webhooks).
    `Flow.PlacedOrder` reads the same record for a session in progress,
    so a call on one whose completion placed the order and could not
    save it is answered with the order (`placedUnsavedErr`,
    `writePlacedUnsaved`).
- **A checkout publishes when it ends, and is readable until then**
  (#108). `Session.ExpiresAt` is every UCP and ACP response's
  `expires_at`. It never moves earlier than a value already published
  (a platform stops polling at it), and the session is kept at least
  until it (`keptUntil`). Each save sets it to the session's own end
  (`Session.expire`): an open or canceled one's half hour, a placed one's
  day. A
  checkout awaiting its payment is the exception: its expiry is its
  order's `paymentDecidedBy` (`Session.AwaitDecision`), when Django's
  sweep will have decided the order, or the session's end when nothing
  will. The gateway holds no payment window, grace or sweep number.
  The UCP render of a placed checkout reads its order
  (`checkout.Pricing.Order`), and takes its status and expiry from it
  (`FollowOrder`, `AwaitDecision`); `checkoutResult` stores what
  changed before it answers (`rendered`, a compare-and-set): a
  checkout publishes only what is stored, one stored meanwhile is read
  and rendered once more, and one whose state cannot be stored is
  answered `order_placed` (`unrenderedErr`). An expired payment link is never
  replaced: `ResumePayment` mints only the first link, and only while
  the order's hold is ahead and the checkout does not tell the
  buyer to wait for the store (it reads the order;
  `ErrPaymentAwaitsStore` answers the checkout), and Django's
  `payment_window_expired` and `order_not_payable` are
  `ErrPaymentWindowClosed`, final for that order (UCP
  `checkout_closed`). A link it minted is stored over a read that
  stored the checkout meanwhile (`keepLink`), so the next complete mints no
  other. ACP has no checkout awaiting a payment.
- **A checkout's totals are Django's quote, and its order is placed at
  the total it showed, from the cart it showed** (#107, #142).
  `checkout.ComputePricing` renders a checkout from one
  `POST /cart/quote` (`django.Client.Quote`), with the very choices the
  order is placed with (`checkout.QuoteRequest`: delivery, pay way,
  region, email): its lines (`Quote.Lines`, the ones Django priced, from
  the read its subtotal and digest come from), every amount and each
  attached coupon's verdict (`Quote.AppliedCoupons`). No cart is read
  beside it, so the lines, the total and the digest one render shows are
  one snapshot (#205). A quote that prices a delivery also
  returns `cartDigest` (`Pricing.CartDigest`): Django's opaque digest of
  what the order would be made of (the lines, the promotions, the
  delivery; not the pay way, whose fee is the expected total's,
  django-api #770). A quote that prices a delivery without a digest is a
  quote that cannot be read.
  The
  gateway adds nothing up of its own: the free thresholds, the promotion
  waiver, the carrier's weight and parcels are Django's. A checkout that
  has not chosen both a delivery and a pay way shows the rows the quote
  priced.
  - **A choice the store refuses is named, not priced.** A delivery the
    store does not ship that way or the cart outgrew
    (`shipping_unavailable`, `shipping_region_unavailable`,
    `shipping_weight_exceeded`, `shipping_parcel_too_large`), or a pay
    way not offered for the delivery or gone (`pay_way_unavailable`,
    `pay_way_not_found`), is left out and the rest quoted again
    (`Pricing.DeliveryRefused`, `PayWayRefused`). An attached coupon the
    order would be refused for (`Quote.BlockingCoupon`) is named too
    (`Pricing.CouponRefused`: remove it); the quote already leaves its
    discount out. Any other refusal of the checkout's data (an email the
    store does not take) leaves only the cart to price
    (`Pricing.InputRefused`), and an empty cart prices nothing
    (`Pricing.CartEmpty`: the open checkout is not ready, `missing` at
    `$.line_items` on both surfaces, and a complete is refused before
    its order). A home address names its region in the quote, before its
    carrier is chosen and after one was refused (`QuoteRequest`; only a
    region the store refuses as data is left out), so the options and
    their prices are those of the region's shipping zone. With no
    carrier delivering to it (`Pricing.RegionUnreached`) the refusal is
    named at the region, not at the option, chosen or not yet. An open
    checkout is then rendered not ready, with an error naming what to
    correct (UCP `incomplete`, ACP `not_ready_for_payment`).
  - **A quote that cannot be read is an error**, never a total without
    a row: the render fails, and each surface answers unavailable (UCP
    `unavailable` with `retryAfterSeconds`, ACP 503). So is a quote in
    another currency than the store's, under which every amount is
    shown.
  - **What was shown is stored, never over a call that holds the
    lock.** Every render of an open checkout sets `Session.Shown`
    (`Session.Show`): the total and the cart digest, and the same total
    of another cart is a change to store. A render of an open checkout
    without an order also records the version of each checkout legal
    text it links first (`checkout.Present`, `Shown.Legal`, below): a
    render that reads them, because the session holds none an order
    can accept, stores what it read. Both surfaces store it through
    `Store.StoreShown` (a create with its session): storing over an
    update or completion would make that call's own save fail. A call that
    took the lock says so in its context (`SessionLock.Held`), and the save
    script looks at the lock's holder in the step that writes: a lock that
    lapsed and is another call's by then is `ErrLocked`. A read holds none
    and takes it for the write. An
    ACP HEAD renders as GET does but sends no body, so it shows nothing
    and stores nothing (`Handler.renderBody`): the order is never placed
    at a total, a cart or a text no answer carried. **A
    changed total that cannot be stored is not published**: the answer
    is busy (the lock is held), changed (stored since) or unavailable
    (Redis failed), never the checkout at it, since its order would be
    placed at the one stored before. A read that stores holds the
    lock for two reads and a write: an update or completion arriving then
    is answered busy (UCP `errCheckoutBusy`, or `errUpdatedUnshown` for an
    update that is stored already; ACP 409), and a pod that
    dies inside it leaves the lock to lapse. An open checkout that other
    requests keep storing is answered as changed (UCP `conflict`), never
    as a placed order.
  - **The order is placed only at it.** `Flow.admit` refuses a checkout
    that has shown no order's total, with its digest (`Shown.OfAnOrder`;
    `ErrTotalNotShown`, which is `ErrNotReady`: read it, then complete),
    and one whose choices the store's quote now refuses, whatever its
    stored status (`ErrChoiceRefused`, also `ErrNotReady`). `Flow.place`
    sends the shown total as `expectedTotal` and the shown digest as
    `expectedCartDigest`. Django creates the order only from exactly
    that cart, and answers another with 409 `cart_changed`
    (`django.ErrCartChanged`), then only at exactly that amount due, and
    answers another with 409 `total_changed` (`django.ErrTotalChanged`).
    Either way nothing was created, the checkout is stored ready again,
    and the key keeps the refusal: UCP's shows, and stores, the total
    and cart now; ACP's 400 shows none, and the next read does. So no
    order is ever placed at a total or from a cart its checkout did not
    show, a same-key retry included. That covers the cart writes of an
    update that outlived its lock under a running completion (#142):
    they change the cart after the render whose digest the completion
    sends. The digest holds no pay way, so a UCP complete that names a
    checkout's first payment method is placed from the cart it showed
    too.
  - **The order accepts the legal texts the checkout linked first**
    (django-api #1140). A render of an open checkout without an order
    (`checkout.Present`, which both surfaces render through) whose
    session holds no versions an order can accept (`Shown.accepted`)
    reads the store's terms and privacy pages
    (`django.CheckoutConsentSlugs`) in the checkout's language, the
    store's default that the links and the order use, and records each
    page's `contentHashes` entry for it in `Shown.Legal`, read when the
    render is, never cached. A later render keeps the versions recorded:
    no read moves what the order accepts, so one the buyer may never
    have been shown (an agent's background read) cannot make the order
    accept a text edited since the buyer was. The edit is Django's to
    refuse, below. A page Django does not have (404), or has no text of
    in that language, is recorded without a version, which no order
    accepts, so the next render reads it again; one that cannot be read,
    or is served without `contentHashes`, fails the render
    (unavailable). `Flow.admit` refuses a checkout whose stored render
    recorded no versions (`ErrTermsNotShown`, which is `ErrNotReady`:
    read it, then complete), and one recorded without a version
    (`django.ErrLegalDocumentUnavailable`: the store can take no order,
    which no retry corrects). `Flow.place` sends the recorded versions
    as `legalDocuments`, always a list. Django answers versions no
    longer in force with 409 `legal_document_changed`
    (`django.ErrLegalDocumentChanged`) and a text gone from the language
    with 409 `legal_document_unavailable`
    (`django.ErrLegalDocumentUnavailable`), nothing created. The
    checkout is stored ready again without its recorded versions, so no
    complete sends them again: one before a render is
    `ErrTermsNotShown`, and the next render presents, and stores, the
    texts in force. UCP's refusal is that render, with Django's code
    first (`legalChangedErr`; `legalUnavailableErr`, do not complete
    again), ACP 400 `invalid_request` with the code (`completeError`).
    The pages are read concurrently (`django.Client.ContentPages`), each
    recorded in its slug's place. What a link leads to is the
    storefront's cached page: for the short window after an edit before
    Django's purge of the storefront cache lands (the `page_config`
    cache surface), a buyer can read the old text while the render
    records, and the order accepts, the new one. The gateway cannot
    close that window.
  - **A destination Django refuses is the platform's to correct.** A
    home delivery's order carries its one street line
    (`Fulfillment.Street`, the house number after the street) and its
    `AddressLine2`, never a street number: Django splits the line. A
    pickup order carries the point (`Fulfillment.PickupPoint`, which the
    quote carries too) and no address or region: Django delivers it to
    the point's (django-api #767). A line it cannot split, a point its
    catalogue does not hold, or a region the store no longer delivers to
    (`django.DestinationRefusedError`), is stored
    on the session (`Session.DestinationRefused`, `NeedDestination` in
    `Session.Missing`), so the checkout reads not ready, and every
    surface sets a delivery through `Session.Deliver`, which drops the
    refusal once the destination changes. A region refused
    (`region_not_served`, `region_required`) is also judged again by
    `ResolveRegion`, against the regions the store serves now. A country
    the store delivers home to none of the regions of is refused there
    (`country_not_served`, the gateway's own refusal), never read as a
    country without regions: Django prices a checkout that names no region
    by the whole-country zone and then refuses its order.
    What a checkout still needs is `Session.Missing`, a list of `Need`
    each surface words and places itself.
- **A submission has the store's lengths, and open checkouts have a
  limit** (`docs/redis-room.md`). `Session.CheckLengths` judges a
  submission as soon as it is read, by the lengths the order body declares
  (`django.OrderCreate`): a text a session keeps of its caller is a field
  of that body, or has a bound of its own. `Session.Account` is whose room
  a session takes in Redis. `Store.Reserve` keeps room for a submission
  while its caller, its store and its kind of caller have some
  (`*room.FullError`, UCP `throttled`), and every script that writes or
  deletes a session keeps the ledgers in the same step (`room.Lua`). No
  save is refused for room, so a surface reserves where a caller's own text
  makes a session longer, before its first write anywhere: to Django's
  cart, or to the checkout it replaces. It reserves for the discount codes
  too, which the session takes only later (`WithDiscountCodes`). A session
  with an order has no account.
- **One live checkout holds a cart** (#141). Two sessions on one cart
  could each place an order, because Django keeps the cart of an order
  that awaits its online payment. The store keeps it to one:
  - `ag:{schema}:checkoutcart:{cartId}` names the session that holds
    the cart. `Store.Create` stores the session and takes the cart in
    one script (`saveScript`): when no session holds the cart, or the
    record still names the holder the caller read (`Store.HolderOf`)
    and that holder is free (`CartHolder.Free`: no record, or a
    session canceled or completed). A cart another session holds is
    `ErrCartHeld`, and nothing is written.
  - The record lives as long as its session: every save sets its
    expiry to the session's, and the save that ends a session and
    `Store.Discard` delete it, each only while it names that session.
    A save writes the record again where Redis holds none (lost to a
    flush or a restore).
  - **A record whose session this release does not read holds the cart
    until the record ends** (`CartHolder.Unread`). A session and its
    record end together, so such a holder is not gone but unknown: a
    session stored under another key version by a pod of another
    release while a key move rolls out, or one Redis lost. Either may
    still place an order, or have placed one. `HolderOf` reads the
    record again after a session it does not find, so a record that
    ended with its session between the two reads frees the cart, and
    one that names another session by then is a holder that changed
    (`ErrSessionChanged`: another create took the cart), which the
    create decides again on (`takeCart`). UCP
    answers the create `conflict` (`errCartUnread`): an order may exist,
    check before starting another checkout. The rule names no version,
    so from the move after `cs:v7` on it holds the cart both ways;
    pods older than it free a cart whose holder they cannot read
    (`docs/agent-protocols-runbook.md`, "Before deploying a release that
    moves the checkout session key"). An operator who deletes a session
    deletes its record with it ("A checkout stuck in progress" there).
  - UCP `create_checkout` with `cart_id` (`mcpsrv.createFromCart`)
    takes a UUID only, in its canonical spelling
    (`checkout.CanonicalCartID`: Django reads every spelling as one
    cart), and reads the holder before any lookup or cart write
    (`cartHolder`). **The newest create holds the cart: an open UCP
    checkout on it is canceled**, with `cancel_checkout`'s own save
    (`handlers.cancel`), and the new session takes its place; the old
    id reads `canceled` from then on. The create's region and payment
    are settled first, so a create the store refuses cancels nothing.
  - **A cart is written only by the checkout that holds it, in that
    checkout's turn.** Django's cart is outside the session's
    compare-and-set, so only a lock keeps one checkout's cart writes
    out of the next checkout's cart. The holder is canceled under its
    own lock (`supersede`): a call at work on it (an update writing
    the cart, a completion) holds that lock, and the create does not
    cancel under it. The create's discount codes are written after its
    checkout took the cart, under the new checkout's lock, which is
    held from before the checkout is stored, so the next create waits
    for that write. A create that fails after it took the cart (the
    code write, the save after it, the render: `handlers.created`)
    discards the new checkout (`handlers.discard`) and leaves the old
    one canceled: the cart then has no checkout. A `line_items`
    create that cannot render is discarded the same way: no create
    leaves a checkout nobody was given.
  - A holder whose order is being placed or awaits its payment keeps
    the cart, and so does an open checkout the caller may not reach
    (another protocol's, or one another platform signed the creation
    of): the create is a `conflict` (`errCartOrderPending`,
    `errCartOrderUnpaid`, `errCartElsewhere`). The first two say that
    an order exists or may, tell the caller not to start another
    checkout, and say where to look with the checkout id or order id
    it already holds.
  - **An order that awaits its payment is asked of Django, not of the
    session** (`orderCanceled`, `django.Client.PlacedOrder`). Django
    cancels an unpaid online order when its payment window ends and
    keeps the cart, while the session reads "awaiting payment" for its
    whole day: only a payment changes it. A checkout whose order
    Django canceled is canceled as an open one is, and the create
    takes the cart, so a shopper who left the payment page can check
    out again, whatever protocol that checkout was (nothing is left
    of it to finish). An order Django no longer has keeps the cart;
    one that cannot be read answers `unavailable`. Two states fail
    closed: a checkout still in progress that names a canceled order,
    for the session's day (`FollowOrder` moves one in progress only to
    `completed`), and a paid order whose payment event never arrived,
    until a read or an event of the checkout completes it. The holder
    check reads the order only for "canceled", and stores nothing.
  - **No answer to a create gives another checkout, or names one or
    its order.** A checkout created unsigned is bound to no platform,
    so the UCP cart capability's "return the existing checkout" is not
    offered.
  - A create that finds the holder changed by another request (a
    cancel that lost its save, a cart another create took), or a call
    at work on it, decides again on what the holder is then,
    `cartCreateRounds` times at most, then answers `conflict`
    (`errCartBusy`).
  - A cart made for its session (`line_items`, ACP) is taken the same
    way. A held one there is a fault: logged, answered unavailable,
    and no session is handed out.
  - Redis can lose the record while the session lives (a flush or a
    restore). Every load of a session touches its cart's record
    (`Store.Load`, `Store.LoadAnyProtocol`), and a session's next save
    writes a lost record again. A session nobody reads or saves, such as
    one left awaiting its payment, can still lose it, and the cart can
    then get a second checkout: the gateway cannot close that alone.
    What holds whatever Redis lost is Django, which refuses an agent's
    order from a cart whose earlier order still awaits its online
    payment (django-api #693). Its `code` is named once,
    `django.CodeCartHasUnpaidOrder`, and `CreateOrder` reports it as
    `django.ErrCartHasUnpaidOrder` (still Django's `*APIError`, so a
    refusal: nothing placed, the session left `ready_for_complete`; the
    key keeps the refusal like any other). Both surfaces branch on that
    sentinel. UCP answers Django's code and sentence with its own hint
    (`cartOrderUnpaidErr`): this checkout placed no order, start no
    other checkout, and once the store cancels that order unpaid this
    checkout can be completed (once the buyer pays it, Django empties
    the cart and the next complete is refused `cart_empty`); the counter
    reads it as `refused`. ACP answers 400 `invalid_request`, code
    `cart_has_unpaid_order`, with the gateway's own message of the same
    meaning (`completeError`). Neither names an order: Django names
    none.
  - **A cart Django no longer serves is gone, not a render to retry,
    and not "nothing happened".** Django removes a guest cart that an
    order emptied or a sign-in merged, so the shopper may have checked
    it out on the store's own site. The render of a checkout without
    an order reads its cart, so a cart Django no longer serves there
    (`checkout.ErrCartGone`, which only a call on the cart gives, by
    `django.CartGone`: another cart served, `cart_not_found`, or a 403; a
    legal page that is refused fails the render as unavailable) is
    `errCheckoutCartGone`, `not_found` with `cartGone`, never "retry", and
    on ACP 404 `not_found` with `msgCartGone` (`writeCartGone`), for a
    render and for an update's cart writes alike. A complete is answered
    the same on both (from `Flow.admit`'s quote, and from the order call by
    Django's `cart_not_found`, which a Resume meets); an outage stays
    `unavailable`. A `cart_id` create answers it with
    `cartIDGone` and "No checkout was created" (`handlers.created`),
    and leaves nothing stored. Both say an order may exist and to
    check with the shopper before starting another checkout or cart:
    never only "start a new one".

## Session key version

A checkout session is `ag:{schema}:cs:v10:{id}`, its lock that plus
`:lock`, the order it placed that plus `:order`. The version is of how
sessions are written, not only of their shape: bump it whenever an older
pod writing the key its own way could undo what a newer one relies on
(v1 pods wrote sessions unconditionally; v2 pods saved one without
keeping its cart's record alive; v3 pods know nothing of the platform
that signed a session's creation, and their save drops it; v4 pods know
nothing of the expiry a session published, and their save drops it; v5
pods know nothing of the total a session showed, which its order is
placed at; v6 pods send an order without its checkout's id, so a resume
of their session would order again; v7 pods know nothing of the cart
digest a session showed, a delivery's address line 2 or a pickup point
without an address, and their save drops them; v8 pods know nothing of
the legal-text versions a session linked, and their save drops them, nor
send them with its order; v9 pods read no UCP key that keeps a refusal,
so a complete refused by a newer pod, and shown the total now, would
order at it when the same call reached them), so the two never share a
session; a session under an older key is not found.
`TestSessionKeyIsVersioned` pins it. The session that holds a cart is
named in `ag:{schema}:checkoutcart:{cartId}` (`cartKey`), a family of
its own: every key under `cs:` belongs to one session.
