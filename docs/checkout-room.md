# Room for checkouts in the gateway's Redis

How long a buyer's fields may be, and how much of the gateway's Redis open checkouts may hold. The code wins over this page: `internal/django/lengths.go`, `internal/checkout/room.go`.

## A buyer's fields have the store's lengths

Every text a caller sends for a checkout is at most as long as Django takes it. The length stands once, on the field of the request body that carries it to Django (`contract:"maxLength=150"` on `django.OrderCreate`, `QuoteRequest` and the others), and is read in three places:

- a checkout is asked as soon as a submission is read (`Session.CheckLengths`), before anything is looked up or stored. UCP answers `invalid` and names the member; ACP answers 400 `invalid` at the member on a create or a complete, and on an update the session with the message at the member;
- the Django client asks each body before it sends it (`Client.do`), so a cart, coupon, alert or order lookup tool is refused the same way without a request;
- the consumer contract carries it, so the deploy gate refuses a Django release that takes less.

Django's schema gives most lengths. It gives none for an order's email (255) and phone (128), which are its models'. The gateway has two of its own: a submission lists at most 10 discount codes (the store applies one, and each other one is listed as refused), and a platform's URL has at most 2,048 bytes. A discount code longer than any coupon's is refused as a code, as before, and fails no checkout.

## Checkouts have a limit

The gateway's Redis drops nothing to make room (`noeviction`). So a checkout is counted from the save that stores it to the end of its life, by its bytes and 384 more for its keys:

| Account | Its share of `CHECKOUT_ROOM_BYTES` | With the default, 24 MiB |
|---|---|---|
| The caller (an IPv4 address or an IPv6 /64, over all stores) | 1/6 | 4 MiB |
| The store | 1/2 | 12 MiB |
| All callers of its kind | all | 24 MiB |

There are two kinds, with room of their own: guests, and customers whose sign-in was verified. A platform's signature makes no caller a customer, because any platform can sign. A checkout of the store's own platform (ACP, which carries the store's token) is not counted.

- A new checkout, or an update that makes one longer, is stored only while all three accounts have room. Else the answer is `throttled` with `retryAfterSeconds`, the time until enough of the account's checkouts have ended. A create is asked before its cart is made.
- What is stored already goes on: a read, a cancel and a complete never wait for room, and a checkout that placed its order is counted no more.
- The save script keeps the ledger in the same step as the checkout (`roomLua`), so every pod counts in one place, by Redis's clock. A ledger is a hash of five-minute slots to the bytes that end in them.

## The arithmetic

An ordinary checkout (a Greek name and address, a platform's URLs, the legal versions, 13 regions) is 2.0 KB, counted as 2.4 KB. An open one lives half an hour after its last save, a canceled one 24 hours.

| One caller's 4 MiB holds | |
|---|---|
| Open checkouts at once | about 1,740 |
| New checkouts, sustained | about 58 a minute, 83,000 a day |
| Canceled checkouts | about 1,740 a day |

`/mcp` in production took 276 calls in the 14 days to 21 November 2026, from all callers together. The first limit an AI app with one address meets is the third: a cart whose checkout is started again cancels the one before. Raise `CHECKOUT_ROOM_BYTES`, and `maxmemory` with it, before an app comes near it: `gateway_tool_calls_total{tool="create_checkout",outcome="throttled"}` says when.

| Of the 128 MB | At most |
|---|---|
| Guests' and customers' checkouts | 48 MiB, whatever the callers and the hours |
| Catalog feeds | about 4.3 MB a store at 10,000 products |
| Chat conversations (24 hours) | bounded by each store's turns an hour (`CHAT_STORE_TURNS_PER_HOUR`) and their length |
| Placed orders | about 2.4 KB for a day, and a link of some 400 bytes for a year |
