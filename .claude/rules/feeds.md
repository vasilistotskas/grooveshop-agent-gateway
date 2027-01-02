---
paths:
  - "internal/feeds/**"
  - "internal/httphdr/**"
---

# Product feeds (`internal/feeds`)

Read this before you change the product feeds for Google, Meta, TikTok and ACP, or the parsing of `If-None-Match` and
`Accept-Encoding` (`internal/httphdr`), which the Server Card uses too. The code wins over this page.

One sweep of a store's catalogue writes every feed. Each is kept in Redis as `ag:{schema}:feed:{format}` with a
`:meta` key. It is fresh until `FEED_FRESH_TTL`, and served stale while it is refreshed until
`FEED_STALE_TTL`.

## The three documents

| | Google (`google`) | Meta and TikTok (`rss`) | ACP (`acp`) |
|---|---|---|---|
| Form | RSS | RSS | JSON |
| `g:brand` for a product without a brand | Left out, because Google asks for the manufacturer's | The store's name, because both require one | No such field |
| `g:identifier_exists` | `no` for a product that Django declares without identifiers (`hasNoIdentifiers`), else left out | Left out. Meta counts the brand as an identifier, and TikTok has no such field | No such field |
| Price per unit (`unit.go`) | `g:unit_pricing_measure` and `g:unit_pricing_base_measure`. At most two decimals, in a smaller unit where a third would be lost | Meta's `unit_price` | `unit_price` |

- The price of one unit is Django's. Never compute it here.
- Neither Google nor Meta has a unit for a wash or a dose. ACP's labels are free.
- Text limits are the strictest of Google, Meta and TikTok. They are named at the top of `rss.go`.
- A description leaves out what the storefront does not show: raw-text elements, and any element with `hidden`
  (`plainText`).

## Writing a feed

- Write each document item by item into its gzip stream (`docStream`), which also hashes and counts it for the
  ETag and `Meta.Size`. **Never hold a whole uncompressed feed in memory.** `memory_measure_test.go` measures
  it (build tag `feedmem`).
- The sweep is the store's work, not the crawler's. Detach it from the request (`context.WithoutCancel`), and
  name no caller to Django (`django.WithoutCaller`).
- It keeps the request's id and store, so that every line it logs names both
  (`TestASweepsDjangoLinesNameTheStoreAndRequest`).

## Serving a feed

- A gzip answer writes the blob as it is stored. Only an identity GET decodes it.
- One weak ETag covers both. A 200 and a HEAD declare `Content-Length`. A 304 carries only `ETag`,
  `Cache-Control` and `Vary`, and an error carries none of the three.
- A revalidation reads the `:meta` key and only touches the blob. The two can be lost apart, by a flush or a
  restore. `TOUCH`, unlike `EXISTS`, marks the blob as read.

### A blob that is missing or damaged

1. Every read of a body checks the gzip header and the trailer's length against the stored size, without
   decoding. A missing or damaged blob is a miss, and the feed is made again.
2. An identity answer is decoded as it is sent, never past its declared length. Its last `holdBack` bytes are
   sent only after gzip has verified the whole.
3. A decode that fails cuts the answer short of its `Content-Length`, and `net/http` closes the connection.
   The blob is logged and dropped (`dropBlob`).
4. The drop compares the `:meta` record that was read with the blob. So a feed written meanwhile stays.

## When a sweep fails

It is logged once, under the request that started it, and counted in `gateway_feed_generation_failures_total`.
Then the store is marked (`ag:{schema}:feed:failed`) for `failureBackoff`. Until the mark expires, or an
invalidation drops it:

- a stale feed is served without a refresh;
- a missing feed answers 503 without a sweep.

| Failure | Marked |
|---|---|
| A sweep that failed, also one that failed before it read the invalidation count (the epoch) | Yes |
| A feed that was written and is gone before it is read back | Yes |
| A feed that was written, and reading it back failed | No, and no log line. The request gets the error |
| A failure that an invalidation overtook: the epoch moved | No |
