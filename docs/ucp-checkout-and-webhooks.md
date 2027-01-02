# UCP fulfillment, checkout operations, and order webhooks

This reference details UCP's fulfillment extension, `update_checkout` and `complete_checkout` semantics, awaiting-payment rendering, `get_order`, and the Django order-event outbox contract. For core UCP rules and signature verification, see `.claude/rules/ucp.md` and `.claude/rules/ucp-signatures.md`.

## Fulfillment extension (`internal/ucp/fulfillment.go`)

Each checkout lists at most two methods: `shipping` (`methods[0]`, always listed) and `pickup` (`methods[1]`, listed when pickup points exist for the country or when already selected). The chosen method holds all `line_item_ids` (defaulting to `shipping` when none is chosen). Updates may identify a method by `id` (`shipping` or `pickup`) instead of `type` (`mcpsrv.methodType`). Placed orders list no options.

- **Shipping**: one destination (`shipping_address`). Send `street_address` as Django `street` (street + house number), `extended_address` as `addressLine2`, and `address_region` via `checkout.ResolveRegion`. Contact fields on the address are ignored (order contact comes from `buyer`). Naming `selected_destination_id: "shipping_address"` without a destination keeps the stored address. One group (`parcel`) lists home-delivery options from `Pricing.ShippingOptions` once country is known; `selected_option_id` picks the provider code.
- **Pickup**: destinations are business locations (`business_location`) selected by opaque `selected_destination_id` (`ucp.PickupLocation.DestinationID`: carrier, 2-letter uppercase country, query-escaped carrier IDs joined by colons; parsed by `ucp.ParsePickupLocation`), including IDs from `find_pickup_points`.
  - Suggest up to 5 nearest ACS points (`AcsNearestStations`) from `Session.Locality` (`checkout.context` country/postal code, persisted when omitted; invalid country codes ignored; failures add `warning` `pickup_points_unlisted`). BOX NOW lockers require a street and are found only via `find_pickup_points`.
  - Look up selected points via `AcsStationByID` (always passing `branch` alongside `externalId` and `countryCode`) or `BoxNowLockerByID`; unknown points fall back to naming by carrier and ID for Django to decide at order time.
  - Render group `pickup_parcel` (one selected option for that network) once a point is chosen. Pickup orders send no address or region.
- **Invalid fulfillment shapes**: reject (applying nothing) unknown method types, mismatched/unknown method IDs, duplicate method types, both methods claiming lines, multiple destinations or groups, or invalid destination IDs.
- **Missing fields and destination refusals**: emit `recoverable` `missing` errors only at rendered paths (`$.buyer`, `…methods[0].destinations`, `…destinations[0].address_region`, `…groups[0].selected_option_id` or `$.fulfillment.methods[0]`, `…methods[1].selected_destination_id`, `$.payment`). Store Django `DestinationRefusedError` (`street_number_missing`, `street_number_is_postcode`, `pickup_point_*`, `region_not_served`, `region_required`) or `country_not_served` on `Session.DestinationRefused` until `Session.Deliver` or `ResolveRegion` clears it.

## `update_checkout` replacement semantics

`update_checkout` replaces the checkout resource:

- `line_items` is required and replaces all cart lines.
- Rendered members (`buyer`; `discounts` when negotiated; `fulfillment` when negotiated) are replaced — omitting them clears them (omitted `discounts` clears cart coupons via idempotent removal).
- Non-rendered members (payment selection: `payment.instruments`, `pay_way_id`) are kept when omitted (`payment: {}` clears selection). Unnegotiated extension members are ignored and kept.
- Keep a previously selected payment method only while offered for the current delivery (`payWayForDelivery`); otherwise resolve the same instrument for the new delivery (`instrumentPayWay`, preferring the already-held method) or drop it.

## `complete_checkout` command semantics

`complete_checkout` never places an order at an unshown total:

- **Same method (or `payment: {}` while one is held)**: place the order.
- **Different method than held**: return stored checkout as `incomplete` with `recoverable` `payment_method_changed` (nothing stored).
- **First method on a checkout holding none**:
  - No fee for this cart (`firstMethodTaken` via `ComputePricing`): store before `Flow.Complete` and place the order against the shown cart digest.
  - Adds a fee: return `incomplete` with `recoverable` `payment_fee_added` (nothing stored; caller must call `update_checkout` first).
  - Unknown `pay_way_id` → `not_found`; unoffered for delivery → `unsupported`; unreadable quote → `unavailable`.
- **Drift refusals from Django**: `total_changed`, `cart_changed`, and `legal_document_changed` store nothing placed and return the refreshed checkout (with updated totals, cart, or legal links) under the refusal; `legal_document_unavailable` is non-retryable.

## Awaiting-payment states (`ucp.awaitingPayment`)

For placed checkouts in `requires_escalation`, render from the live order with one `requires_*` error message checked in order:

| Condition | `continue_url` | Severity / code | Meaning |
|---|---|---|---|
| Provider processing or amount mismatch (`paymentAwaitsReview`) | Order page | `requires_buyer_review` (`payment_processing` / `payment_in_review`) | Do not pay again; awaits store/provider |
| Hold expired (`paymentHoldExpiresAt` passed) | Order page | `requires_buyer_review` (`payment_link_expired`) | Shopper owes nothing; canceled by `expires_at` if sweep is on |
| No open payment hold in Django | Order page | `requires_buyer_review` (`payment_with_store`) | No link minted |
| No payment link yet | Order page | `recoverable` (`payment_link_unavailable`) | Retry `complete_checkout` |
| Failed attempt or payment needed | PSP page | `requires_buyer_input` (`payment_failed` / `payment_required`) | Names link expiry; payable even if sweep is off |

A canceled order renders `canceled` with `info` `order_canceled`; a charged order renders `completed`. Never mint a second payment link (`Flow.ResumePayment`).

## `get_order` and order webhooks

- **`get_order`**: requires a signed request. Look up `ag:{schema}:orderlink:{uuid}` (retained 1 year; holds `checkout_id`, storefront domain, webhook URL, and signing platform). If missing or owned by another/no platform, return `ucp.OrderNotFound` without calling Django. Otherwise fetch `django.Client.PlacedOrder` using the gateway's credential and populate `checkout_id` from the link. Leave `order.fulfillment` as `{}` (destination PII and shipment timestamps are not decoded/exposed).
- **Django outbox (`POST /internal/events/order-status`)**: updates checkout (`Flow.ApplyOrderEvent`), renders the full UCP order, and posts once within `orderEventBudget` (`25s`):

| HTTP status | Meaning |
|---|---|
| `204` | Delivered, no webhook configured, or order link absent past `checkout.CompletionBudget` (logged at warn) |
| `503` | Retryable: Redis/Django/key/tenant failure, `ErrSessionChanged`, missing order link within `CompletionBudget` (with `Retry-After`), or platform timeout/`408`/`429`/`5xx` (forwarding `Retry-After`) |
| `422` | Permanent failure (counted on `gateway_order_webhooks_total{outcome="failed"}`): other platform `4xx`/redirect, non-public target, mismatched store domain, or order gone in Django |
| `400` | Malformed body (missing store, order, UUID `eventId`, or RFC 3339 `occurredAt`) |
