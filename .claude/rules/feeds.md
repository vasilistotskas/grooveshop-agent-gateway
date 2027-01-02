---
paths:
  - "internal/feeds/**"
  - "internal/httphdr/**"
---

# Product feeds (`internal/feeds`, `internal/httphdr`)

This rule applies when changing product feed generation, feed caching, or the `If-None-Match` / `Accept-Encoding` header parsing shared with the Server Card.

## Formats and field rules

One catalog sweep renders all three feed documents and caches them in Redis (`ag:{schema}:feed:{format}` and `:meta`) between `FEED_FRESH_TTL` and `FEED_STALE_TTL`.

| Format | Key | Brand fallback | `g:identifier_exists` | Unit pricing (`unit.go`) |
|---|---|---|---|---|
| Google RSS | `google` | None (manufacturer brand only, `newGoogleWriter`) | `no` when Django sets `hasNoIdentifiers`; omitted otherwise | `g:unit_pricing_measure` (max 2 decimals; downscale unit if a 3rd would be lost) and `g:unit_pricing_base_measure` |
| Meta / TikTok RSS | `rss` | Store name (`newMetaTikTokWriter`) | Omitted (Meta counts the always-present brand as an identifier; TikTok has no field) | Meta `unit_price` (TikTok has no field) |
| ACP JSON | `acp` | — | — | `unit_price` (free labels) |

- Always use Django's `pricePerUnit`; never compute unit prices in the gateway. Neither Google nor Meta defines a unit for a wash or a dose.
- Apply the strictest field limits across Google, Meta, and TikTok (declared at the top of `rss.go`).
- Strip HTML descriptions (`plainText`) by dropping raw-text elements and any element with `hidden`, matching what the storefront hides.

## Streaming, caching, and corruption checks

- Stream each document item by item into its gzip buffer (`docStream`), hashing and counting bytes for `ETag` and `Meta.Size`. Never hold a full uncompressed feed in memory (`memory_measure_test.go`, build tag `feedmem`).
- On revalidation, read the `:meta` key and `TOUCH` the blob (unlike `EXISTS`, `TOUCH` marks the blob read with `:meta`). If the blob is missing or fails its constant-time gzip header and ISIZE trailer check against `Meta.Size`, treat it as a miss and regenerate.
- Serve gzip responses directly from the stored blob. Only identity `GET` decodes the blob, streaming up to its declared length and holding back the final `holdBack` bytes until gzip verifies the CRC and length.
- If decoding fails, cut the response short of `Content-Length` (so `net/http` closes the connection), log the error, and drop the blob (`dropBlob`). `dropBlob` uses a compare-and-delete against the meta record read with the blob so a newer generation stays intact.
- Use one weak `ETag` for both gzip and identity bodies. `200` and `HEAD` always declare `Content-Length`. `304` carries only `ETag`, `Cache-Control`, and `Vary`; error responses carry none of the three.

## Failure backoff and sweep context

- Detach catalog sweeps from the caller (`context.WithoutCancel`) and omit caller headers to Django (`django.WithoutCaller`) because a sweep is store work, not crawler work. Keep the leader's `request_id` and `tenant` so sweep and Django logs carry both (`TestASweepsDjangoLinesNameTheStoreAndRequest`).
- Log a failed generation once under the leader request, increment `gateway_feed_generation_failures_total`, and set the backoff mark (`ag:{schema}:feed:failed`, `failureBackoff`). While marked (until expiry or invalidation), serve stale feeds without refreshing and answer `503` for missing feeds without sweeping.
- Mark a generation whose written feed disappears before read-back, and any failure before reading the invalidation epoch. Do not mark a failure overtaken by an invalidation (epoch moved), or a read-back failure after a successful write (return the error to the caller with no mark or log line).
- `internal/httphdr` parses `If-None-Match` and `Accept-Encoding` for both feeds and the Server Card.
