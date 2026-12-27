# Room in the gateway's Redis

How long a buyer's fields may be, and how much of the gateway's Redis checkouts and chat conversations may hold. The code wins over this page: `internal/django/lengths.go`, `internal/room`.

## A buyer's fields have the store's lengths

Every text a caller sends for a checkout is at most as long as Django takes it. The length stands once, on the field of the request body that carries it to Django (`contract:"maxLength=150"` on `django.OrderCreate`, `QuoteRequest` and the others), and is read in three places:

- a checkout is asked as soon as a submission is read (`Session.CheckLengths`), before anything is looked up or stored. UCP answers `invalid` and names the member; ACP answers 400 `invalid` at the member on a create or a complete, and on an update the session with the message at the member;
- the Django client asks each body before it sends it (`Client.do`), so a cart, coupon, alert or order lookup tool is refused the same way without a request;
- the consumer contract carries it, so the deploy gate refuses a Django release that takes less.

Django's schema gives most lengths. It gives none for an order's email (255) and phone (128), which are its models'. The gateway has two of its own: a submission lists at most 10 discount codes (the store applies one, and each other one is listed as refused), and a platform's URL has at most 2,048 bytes. A discount code longer than any coupon's is refused as a code, as before, and fails no checkout.

## Checkouts and conversations have a limit

The gateway's Redis drops nothing to make room (`noeviction`). So a checkout, an answer an idempotency key keeps for a caller, and a conversation of the chat are counted from the write that stores it to the end of its life, by its bytes and 384 more for its keys. There are three pools, each with `REDIS_ROOM_BYTES` of its own that the others cannot take:

| Pool | What it holds |
|---|---|
| `guests` | The checkouts of callers without a sign-in, and the answers their keys keep |
| `customers` | The same of customers whose sign-in was verified. A platform's signature makes no caller a customer: any platform can sign |
| `chat` | The chat's conversations, by the visitor who started each |

| Account | Its share of a pool | With the default, 20 MiB |
|---|---|---|
| The caller (an IPv4 address or an IPv6 /64, over all stores) | 1/6 | 3.3 MiB |
| The store | 1/2 | 10 MiB |
| All of the pool | all | 20 MiB |

- **A checkout.** A new one, or an update that makes one longer, is stored only while all three accounts have room. Else the answer is `throttled` with `retryAfterSeconds`, the time until enough of what the account holds has ended. A create is asked before its cart is made. What is stored already goes on: a read, a cancel and a complete never wait for room, and a checkout that placed its order is counted no more. A checkout of the store's own platform (ACP, which carries the store's token) is not counted.
- **An answer a key keeps** ([idempotency.md](idempotency.md)) for 24 hours is counted when it placed no order: a refused complete or cancel, a read-back. It is stored only while there is room, and one checkout's keys keep 20 of them. A complete refused past either is `throttled`, and its key is free. The answer to a complete that placed its order waits for no room and takes none.
- **A chat turn** is asked with the shopper's message added to the conversation, before it spends a turn or calls the model, and is refused as every limit of the chat is: 429 `rate_limited` with `Retry-After`. The answer it leads to is stored however long it is.
- **The ledger** is kept by the script that writes the value, in the same step (`room.Lua`), so every pod counts in one place, by Redis's clock. It is a hash of five-minute slots to the bytes that end in them. A value carries its account, so whoever writes it next takes it off the right one.
- **`gateway_room_refusals_total{pool}`** counts the refusals. Django's own throttle of a tool has the same `throttled` outcome in `gateway_tool_calls_total`, and the call limiter counts on `gateway_rate_limited_total`.

A new kind of value a caller can cause to be stored takes a `room.Account`, in one of the pools or its own.

## The arithmetic

An ordinary checkout (a Greek name and address, a platform's URLs, the legal versions, 13 regions) is 2.0 KB, counted as 2.4 KB. An open one lives half an hour after its last save, a canceled one 24 hours.

| One caller's 3.3 MiB holds | |
|---|---|
| Open checkouts at once | about 1,460 |
| New checkouts, sustained | about 49 a minute, 70,000 a day |
| Canceled checkouts | about 1,460 a day |
| Refused completes of an ordinary checkout | about 1,100 a day |

`/mcp` in production took 276 calls in the 14 days to 21 November 2026, from all callers together. A refused complete keeps about 2.7 KB, with one line in the cart. The first limit an AI app with one address meets is the third or the fourth: a cart whose checkout is started again cancels the one before, and each refusal is kept a day.

A conversation lives 24 hours after its last turn (`CHAT_CONVERSATION_TTL`). A store's 10 MiB hold 2,180 bytes for each of the 4,800 turns its hourly limit (`CHAT_STORE_TURNS_PER_HOUR`, 200) allows in a day. An ordinary turn is estimated at 1.4 KB (a question of 100 Greek characters and an answer of 600), so a store at its limit for a whole day holds about 6.7 MB. A visitor's 30 turns a day (`CHAT_VISITOR_TURNS_PER_DAY`) of the longest message and answer are about 360 KB, a tenth of a caller's share.

| Of the 128 MB | At most |
|---|---|
| Checkouts without an order, the answers kept for their callers, and chat, of every store | 60 MiB, whatever the callers and the hours, and the answers of the turns under way |
| Catalog feeds | about 4.3 MB a store at 10,000 products |
| Placed orders | about 2.4 KB for a day, and a link of some 400 bytes for a year |
| ACP idempotency records | about 3 KB a call of a store's own platform, for a day |

Raise `maxmemory` first and `REDIS_ROOM_BYTES` with it, before a pool comes near its limit: the refusals counter and its alert say when.
