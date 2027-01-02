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

Read this before you change a checkout session on either surface, how it completes, its order events or the
cart it holds. These rules keep one checkout to one order. The code wins over this page.

| Before you change | Read |
|---|---|
| How an order is placed, retried or resumed; how long a session lives; order events | [docs/checkout-completion.md](../../docs/checkout-completion.md) |
| Totals, what a checkout showed, the legal texts, a refused delivery | [docs/checkout-pricing.md](../../docs/checkout-pricing.md) |
| Which checkout holds a cart, or a cart write | [docs/checkout-cart.md](../../docs/checkout-cart.md) |
| What an idempotency key keeps | [docs/idempotency.md](../../docs/idempotency.md) |
| How much a caller may store in Redis | [docs/redis-room.md](../../docs/redis-room.md) |
| What only one surface does | [acp.md](acp.md), [ucp.md](ucp.md) |

## One session places one order

Django can take longer than any lock or key lasts. So every guard can expire while its holder still works,
and no rule below rests on a guard that expires.

- **Every save is a compare-and-set** (`saveScript`). It gives the session a new random
  `Session.Revision`, and writes only over the revision that the request loaded. Otherwise it writes
  nothing and returns `ErrSessionChanged`.
- Never write a session in any other way. `Store.Create` writes only where no session is stored.
- `Store.Discard` is the one delete outside the save script. Use it only for a session that its create
  stored, or may have stored, and gave to nobody.
- The revision is random, never a counter or a time. Two requests that save in the same clock tick would
  write the same bytes, and neither could tell its own write from the other's.
- **The save of `complete_in_progress` is the fence.** `Flow.Complete` sends `POST /order` only after that
  save was accepted. So of all the completions that loaded one ready session, one reaches Django. The
  others get `ErrSessionChanged` with `NothingPlaced`.
- go-redis sends a command again when its reply was lost. So every script must recognise its own earlier
  run and report it as done: a claim its token, a save its revision, a settle its value.

## A missing session is never "nothing happened"

An id with no stored session may have placed an order. The session can have expired, been lost to a flush
or a restore, or been stored under another key version.

- Answer with `mcpsrv.errCheckoutGone` on UCP (`not_found`) or `acp.msgSessionGone` on ACP (404). Both say
  to check for an order first: by the order id if the caller holds one, else by the store's order
  confirmation.
- Never answer with only "start a new one".
- On UCP it is the spec's error response: `ucp.status: error`, `unrecoverable`, and no `id`, because that
  schema is closed.

## Who reaches a session

- A session answers only on the surface that created it. One that a platform signed the creation of answers
  only that platform. `Session.Serves(checkout.Caller)` decides, on `Session.Protocol` and
  `Session.Platform`.
- `Session.Platform` is the verified signer of `create_checkout`. It is empty for an unsigned create, which
  any caller of that surface reaches.
- Read with `Store.Load` and lock with `Store.LockSession`. A session the caller may not reach is
  `ErrNotFound`, so it gets the missing-session answer.
- A request that already holds a session checks with `Store.Current` that it is still the stored one, before it writes
  anything elsewhere for it.
- `LockSession` reads the session before it writes the lock. The lock is keyed by the id alone, so a caller
  that may not reach the session must take none.
- Use `Store.LoadAnyProtocol` only where a record of the gateway's own leads to the session: an order event
  (`Flow.ApplyOrderEvent`) and a cart's holder (`Store.HolderOf`).
- `Store.Lock` reads nothing. Use it only for a session being created and for a cart's holder being
  superseded.

## The three states to decide on

Every session is open, canceled, or may have an order. Decide on `Session.Open` and
`Session.MayHaveOrder`, never on `OrderUUID` or on one status.

- `MayHaveOrder` is true while the order is being placed, while it awaits its payment, and once completed.
- Such a session takes no update and no cancel, because neither would touch the order
  (`acp.refuseChange`, `mcpsrv.closedTo`).
- No answer may send the caller to a new checkout while an order for the old one may exist.
- A complete of a session that is not open is answered before the flow (`completeClosed`), so
  `Flow.Complete` only sees an open one. First ask `Flow.Resumable`: a session past its deadline is
  [resumed](../../docs/checkout-completion.md#resume-a-completion-that-never-ended).

## Locks and claims

A lock and an idempotency key are both a `checkout.Claim`: a Redis key that holds
`inflight:<the request's token>` until it expires.

- The lock only makes requests take turns (`Store.Lock`, `ErrLocked`). It lasts `lockSteps` upstream
  timeouts. A request that runs longer loses the lock, never the fence.
- A claim lasts one upstream timeout more than the lock.
- `Settle` and `Release` act only on a key that still holds their own token. `Settle` also writes where
  nobody holds the key. So a request that outlived its claim never touches the next holder's.
- A request that lost its claim answers by what it did: the order it placed, or the session it saved.

## A handler answers only through `finish`

Once `update`, `complete` or `cancel` has loaded its session, it holds a snapshot. The lock can lapse, and
another request can place the order meanwhile. What Django then says (the cart is empty, a line is gone) is
that request's doing.

- The body of these three never writes a response. On ACP it returns an `answer`, on UCP a
  `sessionAnswer`. Only `finish` turns one into a response.
- `fromSnapshot` is an answer made from the loaded session or from what Django said: a refusal, a render, a
  retry already applied. `finish` gives it only while the stored revision is still the loaded one.
  Otherwise it answers by what is stored now.
- `afterSave` is the answer of a request whose own save was just accepted. It is given as it is. **Never use
  it without such a save:** the types do not catch that mistake.
- Show a refused request the stored session, never the snapshot, on which the request may have been applied.
- A create and a read hold no snapshot across a wait, so they answer directly.

## Idempotency keys

One record and one rule serve both surfaces (`internal/checkout/idempotency.go`). Change the table in
[docs/idempotency.md](../../docs/idempotency.md) first, then the code: a test holds each row.

- Take the key before the session is read or locked. It is scoped to the caller (surface, signing platform),
  the operation and, unless a platform signed, the session.
- Keep every final answer, refusals included. Free the key only for an answer that asks for the same call
  again. Each surface maps its own answers (`acp.keptAgainstKey`, `mcpsrv.nextAfter`).
- An answer that placed no order is counted in the caller's room for answers, a pool apart from checkouts
  (`HeldKey.Keep`, `room.Answers`). Answers are kept a day and an open checkout half an hour, so in one pool
  they would hold up new checkouts.
- One checkout's keys keep at most `mostKept` answers to calls that changed nothing
  (`HeldKey.KeepUnchanged`).
- Past either limit (`ErrNotKept`), a refused complete is `throttled` and shows nothing (`errNotKept`). Every
  other answer is given and its key freed.
- Never drop a kept answer to make room: its call would run again.
- An answer that placed an order takes no room and waits for none. Neither does any of ACP's.
- Quote a text of the request that has no length limit with `mcpsrv.quoted`, because the answer is stored.

### Show a refused checkout only after its key is settled

Showing an open checkout stores its total, and the next order is placed at it. A platform that lost the
answer and sent the same call again would order at a total nobody saw. So `refusedToPlace` works in this
order:

1. Render the checkout.
2. Keep that answer against the key.
3. Only then store what it shows.

- A failure before step 3 leaves the total last shown.
- When Redis does not confirm the key's write, or another call has the key, nothing is shown or stored. The
  answer is `unavailable`, and says to send the same call again (`errRefusalUnsettled`).
- A refusal that frees its key shows no open checkout.

## Lengths and room

- Judge a submission with `Session.CheckLengths` as soon as it is read, by the lengths that
  `django.OrderCreate` declares.
- A text a session keeps of its caller must be a field of that order body, or have a bound of its own.
- Reserve room with `Store.Reserve` before the first write anywhere: Django's cart, or the checkout being
  replaced. No save is ever refused for room, so a later step cannot fail on it.
- Include the discount codes in the reservation (`WithDiscountCodes`), which the session takes only later.
- Without room it is a `*room.FullError`, UCP `throttled`.
- Every script that writes or deletes a session updates the ledgers in the same step (`room.Lua`).
- `Session.Account` says whose room a session takes. A session with an order has none.

## The session key and its version

| Key | Holds |
|---|---|
| `ag:{schema}:cs:v10:{id}` | The session |
| The same with `:lock` | Its lock |
| The same with `:order` | The uuid of the order it placed |
| `ag:{schema}:checkoutcart:{cartId}` | The session that holds the cart. A family of its own, because every key under `cs:` belongs to one session |

- The version is of how sessions are written, not only of their shape. Bump it when an older pod, writing
  the key its own way, could drop or undo what a newer one relies on.
- Pods of two versions then never share a session. A session under another version is not found.
- `TestSessionKeyIsVersioned` pins the version, and the comment at `sessionKey` says what each one protects.
- Before you ship a bump, read "Deploying a release that moves the checkout session key" in
  [docs/runbook/operations.md](../../docs/runbook/operations.md).
