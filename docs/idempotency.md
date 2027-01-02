# Idempotency keys

What a repeated call that changes something is answered, on UCP and on ACP. Read it before you change a key, a refusal
of a checkout, or what a replay returns. **Change the table below before the code:** a test holds each row.

One record and one rule serve both surfaces. Each surface only decides which of its answers are final.

| File | Holds |
|---|---|
| `internal/checkout/idempotency.go` | `KeyedCall`, `Fingerprint`, `TakeKey`, `HeldKey.Keep`, `KeepUnchanged`, `Free`, `keyVersion` |
| `internal/checkout/claim.go` | The scripts that take, settle and free a key |
| `internal/mcpsrv/ucp_refusal.go` | UCP: which refusals ask for the same call again (`nextAfter`), and `refusedToPlace` |
| `internal/mcpsrv/ucp_idempotency.go` | UCP: taking a key, its replay, and `errKeyReused` |
| `internal/acp/handler.go` | ACP: the same by status (`keptAgainstKey`) |

## What the specifications ask

**UCP** (`signatures.md`, "Replay Protection", and "Complete Checkout"):

- A key is unique for each client and each type of operation. It is kept for at least 24 hours, and 48 are
  recommended. The gateway keeps it for 24.
- The same key with the same payload returns the cached response. The call does not run again.
- The same key with another payload is refused: -32000 on MCP. A platform must make a new key whenever it changes
  the payload.
- When the keys cannot be read or written, refuse the request.
- An answer that places no order carries the checkout.
- After a lost answer, the platform may send the identical complete again. It "MUST NOT use a new idempotency key
  for that retry".
- Once the checkout is ready again, a new complete needs a new key, even with the same payload.

**ACP** (the idempotency RFC):

- The same key with an identical body returns the original response with its status (§6.3).
- A 5xx is not cached (§6.5). Other responses are kept for at least 24 hours (§6.6).

## The rule

1. **A call takes its key first,** before it reads the checkout or takes its lock.
2. **A final answer is kept for 24 hours, a refusal included.** The same call again gets it, whatever has changed
   since.
3. **An answer that asks for the same call again frees the key:** an outage, a throttle, a conflict, an outcome that
   the store has not confirmed. The same call then runs. One exception: when the call does not know whether its key
   keeps the refusal, it asks for the same call without freeing the key (row 5).
4. **A new attempt after a final refusal takes a new key,** and the refusal says so. After a lost answer, the
   platform sends the same key, or reads the checkout first.
5. **The key keeps a refusal before the checkout stores what it shows.** A refused complete shows the checkout with
   the total now, and the next order is placed at the total last shown. If anything fails before that, the checkout
   still holds the total it showed last, and every later call is judged at that.
6. **Kept answers take room in Redis** ([redis-room.md](redis-room.md)), when they placed no order. One checkout's
   keys keep at most 20 answers to calls that changed nothing.
   - Past either limit, a complete refused on an open checkout is `throttled`, and its key is free. It names no
     wait, because only a refusal needs the room. The platform reads the checkout, settles what it says and
     completes at once.
   - Every other answer is given as it is, and its key is free.
   - No kept answer is dropped to make room: its call would run again.
7. **A kept answer quotes at most 100 characters** of a text in the request that has no length limit: an id, a
   handler, the type of an instrument (`maxQuoted`).

## The cases

`K` is the key of the first call, and `K2` a new one. "Again" is the same call with `K`. The operation is a
complete, unless a row says otherwise. `N/A` is a case that the surface cannot have.

| # | Case | UCP | ACP | Key |
|---|---|---|---|---|
| 1 | Order placed; again | Same answer; no second order | Same bytes, `Idempotent-Replayed: true` | kept |
| 2 | Refused by store or checkout state (total, cart, or legal texts changed; no stock; unpaid order; choice refused; not ready); again after cause is gone | Same refusal; nothing placed | Same refusal, replayed | kept |
| 3 | As 2, with `K2` | New attempt: places order at the shown total | Same, once a read has shown the total | `K2`'s own |
| 4 | Total changed; answer showing it was lost; again | Same refusal and checkout, never an order at the new total | Same refusal; showed no total | kept |
| 5 | As 4, and Redis did not confirm the key stored the refusal | `unavailable`, "send the same call again"; no total shown or stored. Again: the refusal if kept, else `conflict` until claim ends, then runs at the previously shown total | The refusal (shows no total); again as on UCP | kept, or in flight until claim ends |
| 6 | Outage before placing the order; again | Runs and places the order | Same | freed |
| 7 | Throttle; again | Runs and places the order | Same | freed |
| 8 | Conflict (another call holds or changed the checkout); again | Runs and places the order | Same | freed |
| 9 | Store never confirmed the order (lost upstream response); again | Queries the store by checkout ID; one order | Same | freed |
| 10 | Order placed, payment link failed; again | Creates the payment link; one order | N/A (ACP places collect-later orders only) | freed |
| 11 | Order placed, checkout could not be rendered (caller disconnected); again | Completed checkout; one order | Same | freed |
| 12 | Order placed, checkout could not be saved; again | Same `order_placed`; one order | Same 500 `order_placed` | kept |
| 13 | Two concurrent calls with `K` | One order; the other gets `conflict` or the first call's answer | One order; the other gets 409 `idempotency_in_flight` or the replay | one record |
| 14 | Two concurrent calls with `K` and `K2` | One order; while placing, loser gets `conflict`; afterwards, the placed checkout | Same, with 409 | loser's: freed, afterwards kept |
| 15 | Different payload under `K`, after an order or refusal | JSON-RPC error `-32000`, `idempotency_conflict`; nothing done | 422 `idempotency_conflict` | unchanged |
| 16 | Same arguments with different key order or number spelling | Same call | Same call | kept |
| 17 | `K` on another operation, or on another checkout | Another operation: separate call. Another checkout: signed platform gets payload conflict (row 15); unsigned caller gets a separate call | Separate call | its own |
| 18 | `K` from another platform (different signature, or none) | Separate call; never returns the first platform's answer | One platform per store | its own |
| 19 | Redis unavailable for key read or write | `unavailable`; nothing done | 503; nothing done | none |
| 20 | Gateway died while holding `K` | `conflict` until claim expires, then runs against current checkout | 409 until claim expires, then same | in flight, then free |
| 21 | No checkout exists for the ID | `not_found`, each time | 404, each time | UCP freed, ACP kept |
| 22 | Cancel; again with `K` | Same canceled checkout, including when the first answer could not be sent | Same | kept (freed if answer could not be sent) |
| 23 | Cancel an already-canceled checkout with `K2` | `checkout_closed`, in the canceled checkout | 405 | kept |
| 24 | More than 24 hours later | Runs as a new call | Same | expired |
| 25 | As 4, and platform sends `K2` without reading the checkout | Places order at the total the lost answer showed (platform violated spec; see below) | Refused again: no answer showed the new total | `K2`'s own |
| 26 | Order awaits payment; again after it is paid | First answer: `requires_escalation` with payment page. `get_checkout` reports current state | N/A (ACP places collect-later orders only) | kept |
| 27 | Guest or customer checkout whose keys already hold 20 refusals; another refusal with a new key | `throttled` telling platform to read checkout, no wait; no order, no total shown. Again after reading: places order at shown total | No limit (store's own platform) | freed; the 20 stay |
| 28 | Caller, store, or pool out of Redis room ([redis-room.md](redis-room.md)); refused complete | As 27 | No limit | freed |
| 29 | As 28; complete that places its order | Places order; waits for no room and takes none | Same | kept |
| 30 | Cancel; again with `K` after checkout expires (30 min), up to 24 h | Same canceled checkout, even though reading the ID returns `not_found` | Same (read returns 404) | kept |
| 31 | Cancel of a checkout whose keys hold 20 refusals | Canceled checkout; key keeps the answer (a checkout is canceled once) | No limit | kept |
| 32 | As 28; cancel | Canceled checkout; waits for no room. Again: canceled checkout while held, `not_found` after | No limit (as 30) | freed |
| 33 | Different payload under `K` while first call is still running | `conflict`; nothing done. Once first call finishes: row 15 | 409 `idempotency_in_flight`, then row 15 | first call's |
| 34 | As 27 or 28; complete with a new key on a placed checkout | Placed checkout, as without a limit. Again: placed checkout as it is then | No limit | freed |
| 35 | Refused; again while first call is still rendering the checkout | `conflict`, then first call's answer | 409, then same (ACP renders none) | in flight, then kept |
| 36 | Refused, and checkout cannot be rendered | Error response; shows and stores no total. Again: same response immediately | N/A (ACP renders none) | kept |
| 37 | As 27, 28, or 36; then `K2` without reading in between | Refused again, and `missing` after a terms-changed refusal: unshown values are not stored | As 25 | `K2`'s own |
| 38 | Refused and kept, and gateway died or Redis failed before saving the shown total | Again: same refusal and checkout. `K2`: refused again, now stored | N/A | kept |
| 39 | Refused so late that its claim expired, and a retry holds the key | `unavailable`, "send the same call again", which returns the second call's answer | The refusal; again returns the second call's answer | second call's |

Each row's test is named after its number: `TestIdempotency/<number>…` in
`internal/integration/idempotency_test.go`. The rules of ACP alone are in `acp_idempotency_test.go` there, and
which refusals UCP keeps is in `TestWhichRefusalsAKeyKeeps` (`internal/mcpsrv`).

## Where the code decides more than the specification

- **What "the same payload" is.** UCP's REST text compares the raw body. An MCP call has a new JSON-RPC `id` each
  time, so a retry never has the same bytes. The gateway compares the tool's `arguments` as JSON values, as ACP
  does. Any changed argument, `meta` included, is another payload.
- **`order_placed` is kept although it is a 5xx on ACP** (row 12). The order exists, and the stored checkout may not
  say so.
- **A refusal that its key does not keep shows no open checkout on UCP** (rows 5, 8, 27, 28). Point 5 of the rule is
  why.
- **UCP keeps nothing for a checkout that is not held** (row 21). The answer cannot change, and anyone reaches
  `/mcp`, so ids that nobody holds must not fill Redis. ACP's callers carry the store's token.
- **A new key after a lost answer is the platform's fault** (row 25). The lost refusal showed the new total, and the
  next order is placed at it. The gateway cannot tell a lost answer from one that was read.
- **A replay says what the call was answered, not how the checkout is now** (rows 26, 30). A platform reads that with
  `get_checkout`. A replayed cancel names the `expires_at` that the canceled checkout had.
- **The checkout stores what a refusal shows only after the key keeps it** (row 38). Every other answer shows a total
  only once it is stored. A failure between the two writes leaves the total shown before: Django refuses an order
  while the total differs, and takes it when it is that one again.
- **Another payload is refused as such only once the key has an answer** (rows 15, 33). While the first call runs,
  the key holds no fingerprint. "Send it again shortly" is then true for either payload, because nothing was done.
- **A cancel is done even without room to keep its answer** (row 32). Refusing it would hold up a shopper for a
  record. Run again, it changes nothing, and the answer for a checkout that is gone says that it may have been
  canceled.
- **An unsigned caller's key belongs to one checkout** (row 17). A signed platform is a client of its own. Unsigned
  callers cannot be told apart, so one's key must not meet another's.

## The record

The key in Redis is `ag:{schema}:idem:v4:{caller}:{operation}[:{checkout}]:{key}`.

| Part | Is |
|---|---|
| `{caller}` | `acp`, `ucp`, or `ucp@` and the hash of the platform that signed the call |
| `{checkout}` | Left out for a signed platform, and for a create |
| `{key}` | The hash of the platform's key, so that every name has one length, which the room counts |

| While | It holds |
|---|---|
| The call runs | `inflight:<token>`, for as long as a call can take when Django answers each request just inside its timeout |
| The answer is kept | `{"request": <fingerprint>, "answer": <the answer>}` for 24 hours, and the `account` whose room it takes, if any |

- A kept answer holds the buyer's contact and address, as the checkout itself does.
- `ag:{schema}:idem:v4:kept:{checkout}` counts the answers that one checkout's keys keep to calls that changed
  nothing. It ends with the last of them.
- **Bump `keyVersion` when the shape of the record, the fingerprint or the rule changes.** A record of another
  release is then a miss, and never misread.
