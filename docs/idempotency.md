# Idempotency keys

What a repeated state-changing call is answered, on UCP and on ACP. One record and one rule serve both surfaces: `internal/checkout/idempotency.go`. The code wins over this page.

## What the specifications say

UCP 2026-08-25, `signatures.md`, "Replay Protection":

> Duplicate requests return cached responses (no new side effects)

and in its requirements: a key is unique "Per-client, per-operation type"; it is stored for "Minimum 24 hours, recommended 48 hours"; the same key with a matching payload is "Return cached response, do not re-execute"; with another one "Reject with `409 Conflict` (REST) / `-32000` (MCP); do not execute"; "On storage failure: Fail closed (reject request with 503)".

> Platforms therefore **MUST** generate a fresh idempotency key whenever they modify the request payload

UCP `checkout/index.md`, "Complete Checkout": an answer that places no order carries the checkout, "for example `incomplete` for a recoverable change". After a lost answer the platform

> **MAY** submit the identical original Complete Checkout request again with the same idempotency key. The Platform **MUST NOT** use a new idempotency key for that retry.

and a new complete once the checkout is ready again "**MUST** use a fresh idempotency key, even if the payload is unchanged".

ACP 2026-04-17, the idempotency RFC: "Same key + identical body → server MUST return the original response with the same HTTP status code" (§6.3); "Responses with HTTP 5xx status codes MUST NOT be cached against the idempotency key" (§6.5); a response is kept at least 24 hours (§6.6).

## The rule

1. A call takes its key before it reads the checkout or takes its lock.
2. An answer that is **final** is kept against the key for 24 hours, a refusal included. The same call again gets the same answer, whatever has changed since.
3. An answer that asks for **the same call again** (an outage, a throttle, a conflict, an outcome the store has not confirmed) frees the key. The same call again runs. One asks for it without freeing the key: the call does not know whether its key keeps the refusal (row 5).
4. A new attempt after a final refusal takes a new key. The refusal says so. After a lost answer the platform sends the same key, or reads the checkout first.
5. A refused complete shows the checkout, with the total now, and the next order is placed at the total last shown. So the key keeps that answer first, and only then does the checkout store the total it shows. Whatever fails before, the checkout holds the total it showed last, and a call that runs, the same or a new one, is judged at that.
6. What the keys keep for a caller has a limit. An answer that placed no order takes the caller's room among the kept answers ([redis-room.md](redis-room.md)), a room apart from the checkouts'. One checkout's keys keep at most 20 answers to calls that changed nothing. Past either a complete refused on an open checkout is `throttled` and its key is free. It names no wait: only a refusal needs the room, so the platform reads the checkout, settles what it says and sends the complete again at once. Every other answer is given as it is, and its key is free. No kept answer is dropped to make room: its call would run again.
7. A kept answer quotes at most 100 characters of a text of the request that has no length of its own (an id, a handler, an instrument's type).

Each surface owns one mapping from its own answers to "final" or "again": `keptAgainstKey` (ACP, by status) and `nextAfter` (UCP, by the refusal).

## The cases

`K` is the key of the first call, `K2` a new one. "Again" is the same call with `K`. The operation is a complete unless a row says otherwise.

| # | Case | UCP | ACP | Key |
|---|---|---|---|---|
| 1 | The order was placed; again | The same answer, no second order | The same bytes, `Idempotent-Replayed: true` | kept |
| 2 | Refused by the store or by the checkout's state (total, cart or legal texts changed, no stock, an unpaid order, a choice refused, not ready); again, the cause gone | The same refusal; nothing is placed | The same refusal, replayed | kept |
| 3 | As 2, with `K2` | A new attempt: it places the order at the total shown | The same, once a read has shown the total | `K2`'s own |
| 4 | The total changed; the answer, which showed it, was lost; again | The same refusal and checkout, never an order at the new total | The same refusal; it showed no total | kept |
| 5 | As 4, and Redis did not confirm that the key keeps the refusal | `unavailable`, "send the same call again"; no total is shown or stored. Again: the refusal, if it was kept, else `conflict` until the claim ends, then runs at the total shown before | The refusal, which shows no total; again as on UCP | kept, or in flight until its claim ends |
| 6 | An outage before the order; again | Runs, and places the order | The same | freed |
| 7 | A throttle; again | Runs, and places the order | The same | freed |
| 8 | A conflict: another call holds the checkout, or changed it; again | Runs, and places the order | The same | freed |
| 9 | The store never confirmed the order (a lost answer from it); again | Asks the store with the checkout's id; one order | The same | freed |
| 10 | The order is placed, its payment link failed; again | Makes the link; one order | No such case: ACP places collect-later orders only | freed |
| 11 | The order is placed, the checkout could not be rendered (the platform hung up); again | The completed checkout; one order | The same | freed |
| 12 | The order is placed, the checkout could not be saved; again | The same `order_placed`; one order | The same 500 `order_placed` | kept |
| 13 | Two at once with `K` | One order; the other is a `conflict`, or the first one's answer | One order; the other is 409 `idempotency_in_flight`, or the replay | one record |
| 14 | Two at once, `K` and `K2` | One order; while it is placed the loser is a `conflict`, afterwards the placed checkout | The same, with 409 | the loser's: freed, afterwards kept |
| 15 | Another payload under `K`, after an order or after a refusal | JSON-RPC error `-32000`, `idempotency_conflict`; nothing is done | 422 `idempotency_conflict` | as it was |
| 16 | The same arguments in another member order or number spelling | The same call | The same call | kept |
| 17 | `K` on another operation, or on another checkout | Another operation: a call of its own. Another checkout: a signed platform's is another payload (row 15), an unsigned caller's a call of its own | A call of its own | its own |
| 18 | `K` from another platform (another signature, or none) | A call of its own: never the first platform's answer | One platform per store | its own |
| 19 | The keys cannot be read or written (Redis) | `unavailable`; nothing is done | 503; nothing is done | none |
| 20 | The gateway died holding `K` | `conflict` until the claim ends, then runs against the checkout as it is | 409 until then, then the same | in flight, then free |
| 21 | No checkout is held for the id | `not_found`, each time | 404, each time | UCP freed, ACP kept |
| 22 | A cancel; again with `K` | The same canceled checkout, also when the first answer could not be given | The same | kept (freed by an answer that could not be given) |
| 23 | A cancel of a canceled checkout with `K2` | `checkout_closed`, in the canceled checkout | 405 | kept |
| 24 | More than 24 hours later | Runs as a new call | The same | expired |
| 25 | As 4, and the platform sends `K2` without reading the checkout | The order is placed at the total the lost answer showed. The platform broke its rule (below) | Refused again: no answer has shown the new total | `K2`'s own |
| 26 | The order awaits its payment; again, once it is paid | The first answer: `requires_escalation` with its payment page. `get_checkout` tells the state now | No such case: ACP places collect-later orders only | kept |
| 27 | A guest's or customer's checkout whose keys keep 20 refusals already; one more, with a new key | `throttled`, which says to read the checkout and names no wait; no order, and no total is shown. Again, once it was read: the order, at the total the read showed | No limit: the store's own platform | freed; the 20 stay |
| 28 | A caller, store or pool with no room in Redis (redis-room.md); a complete that is refused | As 27 | No limit | freed |
| 29 | As 28; a complete that places its order | The order: it waits for no room, and its answer takes none | The same | kept |
| 30 | A cancel; again with `K` once the checkout is held no more (half an hour later), up to 24 hours | The same canceled checkout, though a read of its id is `not_found` | The same, the read 404 | kept |
| 31 | A cancel of a checkout whose keys keep 20 refusals | The canceled checkout, and its key keeps the answer: a checkout is canceled once | No limit | kept |
| 32 | As 28; a cancel | The canceled checkout: it waits for no room. Again: the canceled checkout while it is held, `not_found` after | No limit: as 30 | freed |
| 33 | Another payload under `K` while the first call still runs | `conflict`; nothing is done. Once the first call was answered: row 15 | 409 `idempotency_in_flight`, then the same | the first call's |
| 34 | As 27 or 28; a complete with a new key of a checkout that placed its order | The placed checkout, as without a limit. Again: the placed checkout as it is then | No limit | freed |
| 35 | Refused; again while the first call still renders the checkout | `conflict`, then what the first call was answered | 409, then the same (ACP renders none) | in flight, then kept |
| 36 | Refused, and the checkout cannot be rendered | The error response, which shows and stores no total. Again: the same, at once | No such case: ACP renders none | kept |
| 37 | As 27 or 28, or as 36; then `K2`, with no read between | Refused again, and `missing` after a refusal for changed terms: what no answer showed is not stored | As 25 | `K2`'s own |
| 38 | Refused and kept, and the gateway died, or Redis failed, before the checkout stored what the answer shows | Again: the same refusal and checkout. `K2`: refused again, now stored | No such case | kept |
| 39 | Refused so late that its claim had ended, and the same call sent again holds the key | `unavailable`, "send the same call again", which is answered what the second one was | The refusal; again what the second one was answered | the second call's |

Each row's test is named after its number: `TestIdempotency/<number>…` in `internal/integration/idempotency_test.go`. The rules of one surface alone (ACP's create, an ACP replay's headers) are in `acp_idempotency_test.go`, and which refusals UCP keeps in `TestWhichRefusalsAKeyKeeps`.

## Where the code decides more than the specification

- **What "the same payload" is.** UCP's REST text compares the hash of the raw body bytes. An MCP call's body holds a JSON-RPC `id` that is new for every request, so a retry never has the same bytes. The gateway compares the tool's `arguments`, as JSON values, which is ACP's own rule (§6.2). A platform that changed any argument, `meta` included, has another payload.
- **`order_placed` for a checkout that was not saved is kept** (row 12), though it is a 5xx on ACP: the order exists, and the stored checkout may not say so.
- **A complete's refusal that its key does not keep shows no open checkout** on UCP (rows 5, 8, 27 and 28). Rule 5 is why.
- **UCP keeps nothing for a checkout that is not held** (row 21). The answer cannot change, and any caller reaches `/mcp`, so ids nobody holds must not fill Redis. ACP's callers carry the store's token.
- **A new key after a lost answer is the platform's fault** (row 25). The refusal it lost showed the new total, which is what the next order is placed at. The specification forbids the new key ("The Platform **MUST NOT** use a new idempotency key for that retry"), and advises to read the checkout first. The gateway cannot tell a lost answer from one that was read.
- **A replay tells what the call was answered, not the checkout's state** (rows 26 and 30): a platform sends a buyer to a payment page from `get_checkout`. A cancel's answer names the `expires_at` the canceled checkout had.
- **The checkout stores what a refusal shows only after the key keeps it.** Every other answer shows a total only once it is stored. A failure between the two writes (row 38) leaves an order to the total shown before: Django refuses it while the total differs, and takes it when the total is that one again.
- **Another payload is refused as one only once its key has an answer** (rows 15 and 33). While the first call runs, its key holds no fingerprint, and "send it again shortly" is true for either payload: nothing was done.
- **A cancel is done though there is no room to keep its answer** (row 32). Refusing it would hold up a shopper for a record: run again, the cancel changes nothing, and the answer of a checkout that is gone says that it may have been canceled.
- **An unsigned caller's key is scoped to the checkout too** (row 17). UCP scopes a key "Per-client, per-operation type". A signed platform is a client. Unsigned callers cannot be told apart, so one's key must not meet another's.

## The record

`ag:{schema}:idem:v4:{caller}:{operation}[:{checkout}]:{key}`, where the key is the hash of the platform's (so a record's name has one length, which the room counts) and the caller is `acp`, `ucp`, or `ucp@` and the hash of the platform that signed the call. The checkout is left out for a signed platform and for a create. While its call runs it holds `inflight:<token>`, for as long as the call can take when the store answers each request just inside its timeout. Then it holds `{"request": <fingerprint>, "answer": <the answer>}` for 24 hours, with the `account` whose room it takes, if any. `ag:{schema}:idem:v4:kept:{checkout}` counts the answers one checkout's keys keep to calls that changed nothing, and ends with the last of them, so there are never more than 20 at a time. The version moves when the record's shape, the fingerprint or the rule changes, so a record of another release is a miss, never misread. A kept answer renders the buyer's contact and address, as the checkout itself does.
