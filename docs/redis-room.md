# Room in the gateway's Redis

How long a buyer's texts may be, and how much checkouts, kept answers and chat conversations may take in Redis. Read it
before you store something that a caller sends, add a field of a buyer, or size `redis-gateway`.

| File | Holds |
|---|---|
| `internal/django/lengths.go` | The lengths, read from the `contract:"maxLength=<n>"` tags |
| `internal/room/room.go` | The pools, the shares, and `room.Lua`, which every script that writes a counted value uses |
| `internal/checkout/store.go`, `internal/chat/store.go` | `Store.Reserve` of checkouts and of conversations |
| `internal/checkout/idempotency.go` | `HeldKey.Keep` and `KeepUnchanged` of kept answers |
| `internal/config/config.go` | `REDIS_ROOM_BYTES` and its minimum |

## A buyer's texts have the store's lengths

A text that a caller sends for a checkout is at most as long as Django takes it. White space around it is not kept
and not counted. The length is written once, as a tag on the request's field (`django.OrderCreate`,
`QuoteRequest` and the others), and read in three places:

| Where | When | The answer |
|---|---|---|
| `Session.CheckLengths` | As soon as a submission is read, before anything is looked up or stored | UCP `invalid`, naming the member. ACP 400 `invalid` at the member, and on an update the session with the message there |
| `Client.do` | Before a body is sent to Django | The cart, coupon, alert and order lookup tools refuse it in the same way, without a request |
| The consumer contract | At deploy | The gate refuses a Django that takes less |

Lengths that do not come from Django's schema:

- **Email (255) and phone (128)** of an order are those of Django's models, because its schema names none.
- **A region** has none. A caller may send its name or its code, and only the store's code is kept.
- **Discount codes:** a submission lists at most 10. The store applies one, and lists each other one as refused. A code
  longer than any coupon is refused as a code, and fails no checkout.
- **A platform's URLs,** of its profile and its order webhook, have at most 512 bytes.

## What is counted

The gateway's Redis drops nothing to make room (`noeviction`). So a value that a caller can cause is counted from the
write that stores it to the end of its life: by its bytes, and 384 more for its keys.

There are four pools. Each has `REDIS_ROOM_BYTES` of its own, which the others cannot take.

| Pool | Holds |
|---|---|
| `guests` | Checkouts of callers without a verified sign-in |
| `customers` | Checkouts of customers whose sign-in was verified. A platform's signature makes nobody a customer, because any platform can sign |
| `chat` | Conversations of the chat, by the visitor who started each |
| `answers` | Answers that UCP's idempotency keys keep and that placed no order, by caller. They are kept for 24 hours and an open checkout for half an hour, so in one pool a day's answers would hold up new checkouts |

In each pool, one store may hold at most half, and one caller at most a sixth. So neither takes it from the others.

Not counted: a checkout that placed its order, the answer to a complete that placed one, and everything of ACP, which
carries the store's own token.

## What needs room, and when

| Value | Judged | Without room |
|---|---|---|
| A new checkout, or an update that makes one longer | Before anything is done for it: the cart it would make or write, the checkout it would replace | `throttled` with `retryAfterSeconds`, and nothing was written. With room, no later step is refused for it |
| A turn of the chat | For the shopper's message, before the turn is spent or the model called | 429 `rate_limited` with `Retry-After`. The assistant's reply is stored however long it is |
| An answer a key keeps ([idempotency.md](idempotency.md)) | When it is stored | A refused complete is `throttled` without a wait, and its key is free. A cancel is done all the same, and its key is free |

What is stored already goes on: a read, a cancel and a complete never wait for room.

## How it is counted

- **A reservation** (`room.Ledger.Reserve`) is for a value that is stored only after other work: a checkout, a chat
  turn. It counts at once what the value will grow by, so that calls at the same moment never share the same room. It
  is given back when the value is stored or the call fails. One whose pod died ends by itself. The write itself is
  counted and never refused.
- **A kept answer** comes after its call's work, so the script that stores it judges it (`HeldKey.Keep`).
- **The ledger** is kept by the script that writes the value, in the same step (`room.Lua`), by Redis's clock. So all
  pods count in one place. It is a hash of five-minute slots to the bytes that end in each.
- A value carries its account, so whoever writes it next takes it off the right one.

**To store a new kind of value that a caller can cause,** give it a `room.Account`, in one of the pools or a new one.
Encode it with `text.JSON`, so that it is as long as what was sent.

## Sizing

- `REDIS_ROOM_BYTES` is 20 MiB by default, and at least 4 MiB. Redis rounds its allocations up, at some lengths by a
  quarter, so four full pools can take 100 MiB.
- The rest of Redis's `maxmemory` is for what is not counted: the feeds, placed orders and their links, ACP's
  idempotency records, the signing keys.
- Raise `maxmemory` first, and `REDIS_ROOM_BYTES` with it, before a pool comes near its limit.
- `gateway_room_refusals_total{pool}` says when a pool is full. Two other limits look alike: Django's own throttle of
  a tool is `throttled` in `gateway_tool_calls_total` too, and the call limiter counts on
  `gateway_rate_limited_total`.
