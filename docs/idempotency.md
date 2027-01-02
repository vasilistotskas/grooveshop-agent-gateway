# Idempotency keys

This page specifies how repeated state-changing checkout calls behave on UCP and ACP. Read it before changing idempotency handling, checkout refusals, or replay storage, and update the case table before changing the code. The code wins over this page.

One record format and one rule serve both surfaces (`internal/checkout/idempotency.go`). Each surface owns only its mapping from answers to final or retryable: `keptAgainstKey` (ACP, by HTTP status) and `nextAfter` (UCP, by refusal).

## Specification requirements

- **UCP (`2026-08-25`, `signatures.md`, Replay Protection):**
  - Keys are unique per client and per operation type, and stored for at least 24 hours (48 hours recommended).
  - Same key + matching payload returns the cached response without re-executing.
  - Same key + different payload is rejected with `409 Conflict` (REST) or `-32000` (MCP) without executing.
  - Storage failure fails closed (`503` / unavailable).
  - Platforms must generate a fresh key whenever they modify the payload.
- **UCP (`checkout/index.md`, Complete Checkout):**
  - A refusal that places no order carries the checkout (for example `incomplete` for a recoverable change).
  - After a lost answer, the platform may retry the identical Complete Checkout call with the same key and must not use a new key for that retry.
  - A new complete attempt once the checkout is ready again must use a fresh key, even if the payload is unchanged.
- **ACP (`2026-04-17`, Idempotency):**
  - Same key + identical body returns the original response with the same HTTP status (§6.3).
  - HTTP 5xx responses are not cached against the key (§6.5).
  - Responses are kept for at least 24 hours (§6.6).

## The rule

1. **Take the key first.** A call claims its idempotency key before reading the checkout or taking the checkout lock.
2. **Keep final answers for 24 hours.** Any final answer, including a refusal, is stored against the key for 24 hours. Repeating the same call returns that stored answer, whatever has changed since.
3. **Free the key on retryable answers.** An answer that asks for the same call again (outage, throttle, conflict, or unconfirmed store outcome) frees the key so the retry runs. The one exception is when the gateway does not know whether the key stored a refusal (row 5): the key is not freed.
4. **Use a new key for a new attempt.** After a final refusal, a new attempt must use a new key, and the refusal text says so. After a lost answer, the platform either retries with the same key or reads the checkout first.
5. **Store the refusal before updating the shown total.** A refused complete returns the checkout with its current total, and the next order is placed at the total last shown. The gateway therefore stores the refusal on the key first, and only then saves the new shown total on the checkout. If anything fails earlier, the checkout keeps its previous shown total, and the next call is judged against it.
6. **Bound stored refusals in Redis.** Kept answers that placed no order use the caller's `answers` room pool ([redis-room.md](redis-room.md)), separate from checkout pools. One checkout's keys keep at most 20 answers to calls that changed nothing.
   - Past either limit, a refused complete on an open checkout returns `throttled` with no wait and frees its key. Only a refusal needs room, so the platform can read the checkout, fix the issue, and complete immediately.
   - Every other answer is returned as-is and its key is freed.
   - No kept answer is evicted to make room, because evicting it would let its call run again.
7. **Cap quoted request text.** A kept answer quotes at most 100 characters of any unbounded request string (an ID, a handler name, or an instrument type).

## The cases

`K` is the first call's key, `K2` is a new key, and "again" means repeating the same call with `K`. Every row is a `complete` call unless noted otherwise.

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

Each row maps to `TestIdempotency/<number>...` in `internal/integration/idempotency_test.go`. Single-surface rules (ACP create, ACP replay headers) live in `internal/integration/acp_idempotency_test.go`, and UCP refusal retention lives in `TestWhichRefusalsAKeyKeeps` (`internal/mcpsrv/ucp_refusal_test.go`).

## Gateway decisions beyond the specifications

- **Payload equality.** UCP's REST spec hashes raw body bytes, but an MCP call carries a fresh JSON-RPC `id` on every request. The gateway therefore compares tool `arguments` as canonical JSON values, matching ACP §6.2. Changing any argument, including `meta`, is a different payload.
- **Keeping 500 `order_placed` (row 12).** Even though ACP forbids caching 5xx responses, `order_placed` for an unsaved checkout is kept because the order already exists and the stored checkout may not reflect it.
- **No open checkout on unkept UCP refusals (rows 5, 8, 27, 28).** A refused complete whose key does not keep the answer never shows an open checkout, following rule 5.
- **No UCP record for missing checkouts (row 21).** Any caller can reach `/mcp`, so unknown IDs must not consume Redis space. ACP callers carry the store's token and do keep 404s.
- **New key after a lost answer (row 25).** The lost refusal showed the new total, which the next order uses. Because the gateway cannot distinguish a lost answer from a read one, sending a new key without reading violates the UCP spec and places the order at that total.
- **Replays reflect the original answer, not live state (rows 26, 30).** A replayed `requires_escalation` stays `requires_escalation` even after payment; platforms should call `get_checkout` for live state. A replayed cancel keeps the `expires_at` the canceled checkout had.
- **Shown total is saved only after the key keeps the refusal (row 38).** Every other response shows a total only after storing it. If a failure occurs between the two writes, the checkout retains the prior shown total: Django refuses if the total differs and accepts if it matches again.
- **Payload conflict applies only after the first call settles (rows 15, 33).** While the first call is in flight, the key stores no fingerprint yet, so `conflict` ("send it again shortly") is accurate for any payload because nothing has settled.
- **Cancels bypass room limits (row 32).** Refusing a cancel for lack of Redis room would block a shopper over a cache record. Re-running the cancel changes nothing, and a missing checkout already tells the caller it may have been canceled.
- **Unsigned UCP keys are scoped to the checkout (row 17).** UCP scopes keys per client and operation. Signed platforms are distinct clients, while unsigned callers cannot be told apart and must not collide across checkouts.

## The record

- **Key format:** `ag:{schema}:idem:v4:{caller}:{operation}[:{checkout}]:{key}`.
  - `{key}` is the SHA-256 hex digest of the platform's key so every key name has fixed length for Redis room accounting.
  - `{caller}` is `acp`, `ucp`, or `ucp@<sha256(platform)>` for a signed UCP platform.
  - `:{checkout}` is omitted for signed platforms and for `create` operations.
- **In-flight value:** `inflight:<token>`, held for the maximum time a call can take when Django answers each request just inside its timeout.
- **Settled value:** `{"request": "<fingerprint>", "answer": <answer>, "account": ...}` (with `account` omitted when uncounted), kept for 24 hours. A kept answer renders the buyer's contact and address, just as the checkout itself does.
- **Unchanged-call counter:** `ag:{schema}:idem:v4:kept:{checkout}` counts answers kept for calls that changed nothing on that checkout (max 20) and expires with the last of them.
- **Key versioning:** Bump `keyVersion` (`v4`) whenever the record shape, fingerprint, or rule changes, so records from another release are misses rather than misread.

## Source files

| File | What it does |
|---|---|
| `internal/checkout/idempotency.go` | `KeyedCall`, `Fingerprint`, `TakeKey`, `HeldKey.Keep`, `KeepUnchanged`, `Free`, `keyVersion` |
| `internal/checkout/claim.go` | `inflight:` claim script and lease |
| `internal/mcpsrv/ucp_idempotency.go` | UCP key claim, replay, settle, and `errKeyReused` (`-32000`) |
| `internal/mcpsrv/ucp_refusal.go` | `nextAfter` and `refusedToPlace` |
| `internal/mcpsrv/helpers.go` | `maxQuoted` (100-character quote cap) |
| `internal/acp/handler.go` | ACP key handling and `keptAgainstKey` |
| `internal/integration/idempotency_test.go` | `TestIdempotency` (rows 1–39) |
| `internal/integration/acp_idempotency_test.go` | ACP-specific idempotency tests |
| `internal/mcpsrv/ucp_refusal_test.go` | `TestWhichRefusalsAKeyKeeps` |
