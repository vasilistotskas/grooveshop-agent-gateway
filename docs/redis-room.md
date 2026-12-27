# Room in the gateway's Redis

How long a buyer's fields may be, and how much of the gateway's Redis checkouts and chat conversations may hold. The code wins over this page: `internal/django/lengths.go`, `internal/room`.

## A buyer's fields have the store's lengths

Every text a caller sends for a checkout is at most as long as Django takes it, without the white space around it, which is not kept. The length stands once, on the field of the request body that carries it to Django (`contract:"maxLength=150"` on `django.OrderCreate`, `QuoteRequest` and the others), and is read in three places:

- a checkout is asked as soon as a submission is read (`Session.CheckLengths`), before anything is looked up or stored. UCP answers `invalid` and names the member; ACP answers 400 `invalid` at the member on a create or a complete, and on an update the session with the message at the member;
- the Django client asks each body before it sends it (`Client.do`), so a cart, coupon, alert or order lookup tool is refused the same way without a request;
- the consumer contract carries it, so the deploy gate refuses a Django release that takes less.

Django's schema gives most lengths. It gives none for an order's email (255) and phone (128), which are its models'. A region has none of its own: a caller may name it by its code or its name, and only the store's code is kept. The gateway has two lengths of its own: a submission lists at most 10 discount codes (the store applies one, and each other one is listed as refused), and a platform's URL (its profile's, its order webhook's) has at most 512 bytes. A discount code longer than any coupon's is refused as a code, as before, and fails no checkout.

## Checkouts and conversations have a limit

The gateway's Redis drops nothing to make room (`noeviction`). So a checkout, an answer an idempotency key keeps for a caller, and a conversation of the chat are counted from the write that stores it to the end of its life, by its bytes and 384 more for its keys. There are four pools, each with `REDIS_ROOM_BYTES` of its own that the others cannot take:

| Pool | What it holds |
|---|---|
| `guests` | The checkouts of callers without a sign-in |
| `customers` | The checkouts of customers whose sign-in was verified. A platform's signature makes no caller a customer: any platform can sign |
| `chat` | The chat's conversations, by the visitor who started each |
| `answers` | The answers UCP's idempotency keys keep that placed no order, by the caller. They are kept 24 hours and an open checkout half an hour, so in one pool a day's answers would hold up new checkouts |

One caller, and one store, may hold only a part of a pool (`internal/room`), so neither takes it from the others.

- **A checkout.** A new one, or an update that makes one longer, has its room reserved before anything is done for it, the cart it would make or write and the checkout it would replace included (`checkout.Store.Reserve`). Without room the answer is `throttled` with `retryAfterSeconds`, and nothing was written; with it, no later step is refused for room. What is stored already goes on: a read, a cancel and a complete never wait for room, and a checkout that placed its order is counted no more. A checkout of the store's own platform (ACP, which carries the store's token) is not counted.
- **An answer a key keeps** ([idempotency.md](idempotency.md)) for 24 hours is counted when it placed no order: a refused complete, a cancel, a read-back. It is stored only while there is room, and one checkout's keys keep at most 20 to calls that changed nothing. A complete refused past either is `throttled` without a wait, and its key is free: a complete that places its order needs no room, so the platform reads the checkout, settles what it says and completes at once. A cancel there is no room to keep the answer of is done all the same, and its key is free. The answer to a complete that placed its order waits for no room and takes none.
- **A chat turn** reserves room for the shopper's message in the conversation, before it spends a turn or calls the model, and is refused as every limit of the chat is: 429 `rate_limited` with `Retry-After`. The answer it leads to is stored however long it is.
- **A reservation** (`room.Ledger.Reserve`) judges what is stored only after other work: a checkout, a chat turn. It counts at once what the value will grow by, so calls at the same moment never share the same room, and is given back when the value is stored or the call fails; one whose pod died ends by itself. The write itself is counted and never refused. A kept answer comes after its call's work, so the script that stores it judges it (`checkout.HeldKey.Keep`).
- **The ledger** is kept by the script that writes the value, in the same step (`room.Lua`), so every pod counts in one place, by Redis's clock. It is a hash of five-minute slots to the bytes that end in them. A value carries its account, so whoever writes it next takes it off the right one.
- **`gateway_room_refusals_total{pool}`** counts the refusals. Django's own throttle of a tool has the same `throttled` outcome in `gateway_tool_calls_total`, and the call limiter counts on `gateway_rate_limited_total`.

A new kind of value a caller can cause to be stored takes a `room.Account`, in one of the pools or its own, and is encoded with `text.JSON`, so it is as long as what was sent.

## Sizing

`REDIS_ROOM_BYTES` is 20 MiB by default. Redis rounds its allocations up, by a quarter at some lengths, so four full pools can take 100 MiB of its memory. The rest of its `maxmemory` is for what is not counted: the catalog feeds, placed orders and their links, ACP's idempotency records, the signing keys. Raise `maxmemory` first and `REDIS_ROOM_BYTES` with it, before a pool comes near its limit: the refusals counter says when.
