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
3. An answer that asks for **the same call again** (an outage, a throttle, a conflict, an outcome the store has not confirmed) frees the key. The same call again runs.
4. A new attempt after a final refusal takes a new key. The refusal says so.
5. A complete that was refused shows the checkout, with the total now, only once its key keeps a refusal. The next order is placed at the total last shown, so a call that could still run again must never be the one that showed it.

Each surface owns one mapping from its own answers to "final" or "again": `keptAgainstKey` (ACP, by status) and `nextAfter` (UCP, by the refusal).

## The cases

`K` is the key of the first call, `K2` a new one. "Again" is the same call with `K`. The operation is a complete unless a row says otherwise.

| # | Case | UCP | ACP | Key |
|---|---|---|---|---|
| 1 | The order was placed; again | The same answer, no second order | The same bytes, `Idempotent-Replayed: true` | kept |
| 2 | Refused by the store or by the checkout's state (total, cart or legal texts changed, no stock, an unpaid order, a choice refused, not ready); again, the cause gone | The same refusal; nothing is placed | The same refusal, replayed | kept |
| 3 | As 2, with `K2` | A new attempt: it places the order at the total shown | The same, once a read has shown the total | `K2`'s own |
| 4 | The total changed; the answer, which showed it, was lost; again | The same refusal and checkout, never an order at the new total | The same refusal; it showed no total | kept |
| 5 | As 4, and the refusal could not be recorded | The error response, which shows and stores no total; again runs, at the total shown before | The refusal, which shows no total; again runs at the total shown before | in flight until its claim ends |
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
| 17 | `K` on another checkout, or on another operation of the same one | A call of its own | A call of its own | its own |
| 18 | `K` from another platform (another signature, or none) | A call of its own: never the first platform's answer | One platform per store | its own |
| 19 | The keys cannot be read or written (Redis) | `unavailable`; nothing is done | 503; nothing is done | none |
| 20 | The gateway died holding `K` | `conflict` until the claim ends, then runs against the checkout as it is | 409 until then, then the same | in flight, then free |
| 21 | No checkout is held for the id | `not_found`, each time | 404, each time | UCP freed, ACP kept |
| 22 | A cancel; again with `K` | The same canceled checkout, also when the first answer could not be given | The same | kept (freed by an answer that could not be given) |
| 23 | A cancel of a canceled checkout with `K2` | `checkout_closed`, in the canceled checkout | 405 | kept |
| 24 | More than 24 hours later | Runs as a new call | The same | expired |

Each row's test is named after its number: `TestIdempotency/<number>…` in `internal/integration/idempotency_test.go`. The rules of one surface alone (ACP's create, an ACP replay's headers) are in `acp_idempotency_test.go`, and which refusals UCP keeps in `TestWhichRefusalsAKeyKeeps`.

## Where the code decides more than the specification

- **What "the same payload" is.** UCP's REST text compares the hash of the raw body bytes. An MCP call's body holds a JSON-RPC `id` that is new for every request, so a retry never has the same bytes. The gateway compares the tool's `arguments`, as JSON values, which is ACP's own rule (§6.2). A platform that changed any argument, `meta` included, has another payload.
- **`order_placed` for a checkout that was not saved is kept** (row 12), though it is a 5xx on ACP: the order exists, and the stored checkout may not say so.
- **A complete's refusal that its key does not keep shows no open checkout** on UCP (rows 5 and 8): it is the spec's error response. Rule 5 is why.
- **UCP keeps nothing for a checkout that is not held** (row 21). The answer cannot change, and any caller reaches `/mcp`, so ids nobody holds must not fill Redis. ACP's callers carry the store's token.

## The record

`ag:{schema}:idem:v4:{caller}:{operation}[:{checkout}]:{key}`, where the caller is `acp`, `ucp`, or `ucp@` and the hash of the platform that signed the call. While its call runs it holds `inflight:<token>`, for as long as the call can take when the store answers each request just inside its timeout. Then it holds `{"request": <fingerprint>, "answer": <the answer>}` for 24 hours. The version moves when the record's shape, the fingerprint or the rule changes, so a record of another release is a miss, never misread. A kept answer renders the buyer's contact and address, as the checkout itself does.
