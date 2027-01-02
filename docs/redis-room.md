# Room in the gateway's Redis

This page explains the length limits on buyer input and the Redis memory pools that bound checkouts, chat conversations, and kept idempotency answers. Read it before adding a caller-written Redis value, changing a buyer field, or sizing `redis-gateway`. The code wins over this page.

## Buyer field lengths

Every text a caller submits for a checkout must fit Django's limit after surrounding whitespace is trimmed. Surrounding whitespace is not stored.

Each limit is declared once as `contract:"maxLength=<n>"` on the Django request struct (`django.OrderCreate`, `QuoteRequest`, and the other request types) and enforced in three places:

1. **Checkout submission (`Session.CheckLengths`).** Checked as soon as the submission is read, before any lookup or write. UCP returns `invalid` naming the member; ACP returns 400 `invalid` at the member on create or complete, and returns the session with the error at the member on update.
2. **Django client (`Client.do`).** Checked before every request, so cart, coupon, alert, and order-lookup tools are refused without an upstream call.
3. **Consumer contract.** Exported into `contract/django-consumer.openapi.json`, so the deploy gate refuses a Django release that lowers a limit.

Exceptions and gateway-only limits:

- **Email (255) and phone (128).** Django's OpenAPI schema omits these lengths, so the gateway uses Django's model limits.
- **Region.** No length check runs on the raw input because callers may send a region code or name; only the store's resolved code is stored.
- **Discount codes.** A submission may list at most 10 codes. The store applies one and lists the rest as refused. A code longer than a coupon's max length is refused as an invalid code without failing the checkout.
- **Platform URLs.** A platform's profile URL and order webhook URL are capped at 512 bytes.

## Redis memory pools

The gateway's Redis uses `maxmemory-policy noeviction` and never evicts keys to make space. Every caller-created value is therefore counted from the write that stores it until its expiry, by its byte size plus 384 bytes of key overhead.

Four pools divide this space. Each pool gets its own `REDIS_ROOM_BYTES` allowance that other pools cannot borrow:

| Pool | What it holds |
|---|---|
| `guests` | Checkouts of callers without a verified customer sign-in |
| `customers` | Checkouts of signed-in customers. A platform's RFC 9421 signature does not make a caller a customer, because any platform can sign |
| `chat` | Storefront chat conversations, keyed by the visitor who started each |
| `answers` | Answers kept by UCP idempotency keys that placed no order, keyed by caller. Separate from checkout pools because answers live 24 hours while open checkouts live 30 minutes, so a day's answers would otherwise block new checkouts |

Within each pool, one store may hold at most half (`1/2`) and one caller at most a sixth (`1/6`), so neither can starve the others.

### How each surface uses room

- **Checkouts.** Creating a checkout, or updating one so it grows, reserves room before any other work (`checkout.Store.Reserve`), including the cart it creates or writes and any checkout it replaces. If room is full, nothing is written and the call returns `throttled` with `retryAfterSeconds`. Once room is reserved, no later step is refused for room.
- **Existing and placed checkouts.** Reads, cancels, and completes never wait for room. A checkout that placed its order is no longer counted. ACP checkouts carry the store's own token and are not counted.
- **Kept idempotency answers.** Answers to calls that placed no order (a refused complete, a cancel, or a read-back) are kept for 24 hours ([idempotency.md](idempotency.md)) only while there is room. One checkout's keys keep at most 20 answers to calls that changed nothing.
  - A refused complete past either limit returns `throttled` with no wait and frees its key. Because a complete that places an order needs no room, the platform can read the checkout, resolve the issue, and complete immediately.
  - A cancel with no room to store its answer still cancels the checkout and frees its key.
  - A complete that placed an order waits for no room and takes none.
- **Chat turns.** A turn reserves room for the shopper's message before spending a turn or calling the model. Without room, it returns 429 `rate_limited` with `Retry-After`. The assistant's reply is stored regardless of length.

### Reservations and the ledger

- **Reservations (`room.Ledger.Reserve`).** Used when work happens before the value is written (checkouts and chat turns). The reservation counts the expected growth immediately so concurrent calls cannot claim the same space. It is released when the value is written or the call fails, and expires automatically if the pod dies. The final write is counted and never refused.
- **Direct writes (`checkout.HeldKey.Keep`).** Kept answers are written after the call finishes, so the write script checks and updates room in one step.
- **Atomic ledger (`room.Lua`).** The Lua script that writes a value updates the ledger in the same step using Redis's clock, so all pods agree. Each ledger is a hash of 5-minute slots mapping to bytes expiring in that slot. Every stored value carries its `account` field so the next writer deducts it from the right account.
- **Adding a new caller-stored value.** Assign it a `room.Account` in an existing pool or a new pool, and encode it with `text.JSON` so HTML escaping does not inflate its stored size.

## Sizing and monitoring

`REDIS_ROOM_BYTES` defaults to 20 MiB (minimum 4 MiB). Redis rounds allocations up by up to a quarter at some sizes, so four full pools can consume about 100 MiB.

The rest of Redis `maxmemory` must cover uncounted data: catalog feeds, placed orders and their links, ACP idempotency records, and signing keys. Raise `maxmemory` first and `REDIS_ROOM_BYTES` alongside it before a pool nears its limit.

Watch `gateway_room_refusals_total{pool}` to see when a pool is full. Do not confuse it with Django's tool throttle (which also reports `throttled` in `gateway_tool_calls_total`) or the request rate limiter (`gateway_rate_limited_total`).

## Source files

| File | What it does |
|---|---|
| `internal/django/lengths.go` | `CheckLengths` and `contract:"maxLength=<n>"` validation |
| `internal/checkout/session.go` | `Session.CheckLengths` |
| `internal/checkout/discounts.go` | 10-code cap (`maxDiscountCodes`) |
| `internal/ucp/platform_url.go` | 512-byte platform URL cap (`maxPlatformURL`) |
| `internal/room/room.go` | Pools, shares, `room.Lua` ledger, `Reserve`, and `Set` |
| `internal/checkout/store.go` | `Store.Reserve` for checkout sessions |
| `internal/checkout/idempotency.go` | `HeldKey.Keep`, `KeepUnchanged`, and the 20-answer cap (`mostKept`) |
| `internal/chat/store.go` | `Store.Reserve` for chat conversations |
| `internal/config/config.go` | `REDIS_ROOM_BYTES` default and `minRedisRoom` floor |
