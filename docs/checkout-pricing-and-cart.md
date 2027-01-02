# Checkout pricing, legal consent, cart ownership, and order events

This reference explains how the gateway prices checkouts, binds orders to shown totals and legal texts, enforces single-checkout cart ownership, and applies Django order events. For core concurrency and session invariants, see `.claude/rules/checkout.md`.

## Pricing from Django quotes

`checkout.ComputePricing` renders every open checkout from a single `POST /cart/quote` (`django.Client.Quote`) using the exact choices the order will use (`QuoteRequest`: delivery, pay way, region, email). No separate cart read is made, so lines (`Quote.Lines`), subtotal, amounts, coupon verdicts (`Quote.AppliedCoupons`), and `cartDigest` (`Pricing.CartDigest`) come from one snapshot.

- **No local math**: the gateway never computes totals, free-shipping thresholds, promotion waivers, or parcel weights. A quote pricing delivery without `cartDigest`, or in a currency other than the store's, is a render error (`unavailable` / `503`).
- **Refused choices are named, not priced**:
  - Refused delivery (`shipping_unavailable`, `shipping_region_unavailable`, `shipping_weight_exceeded`, `shipping_parcel_too_large`) or pay way (`pay_way_unavailable`, `pay_way_not_found`) is omitted and the rest re-quoted (`Pricing.DeliveryRefused`, `PayWayRefused`).
  - Blocking coupons (`Quote.BlockingCoupon`) are reported in `Pricing.CouponRefused` (discount already excluded).
  - Invalid buyer data (such as a rejected email) falls back to pricing the cart alone (`Pricing.InputRefused`).
  - Empty carts (`Pricing.CartEmpty`) render not ready (`missing` at `$.line_items`) and fail `complete` before placing an order.
  - Home addresses always pass their region to the quote (unless refused as data); if no carrier delivers there, report `Pricing.RegionUnreached` at the region rather than the option.
- **Storing what was shown (`Session.Shown`)**: every open render records total, `cartDigest`, and first-linked legal versions (`Shown.Legal`) via `Store.StoreShown`. A caller holding the session lock signals it via `SessionLock.Held` (the Lua script returns `ErrLocked` if the lock lapsed); reads acquire the lock briefly. ACP `HEAD` renders nothing and stores nothing. Never publish a changed total that could not be stored (return busy, changed, or unavailable instead).
- **Enforcing shown state at order placement**: `Flow.admit` refuses checkouts missing a shown total/digest (`ErrTotalNotShown` → `ErrNotReady`) or with refused choices (`ErrChoiceRefused`). `Flow.place` sends `expectedTotal` and `expectedCartDigest`; Django answers drift with `409` `cart_changed` or `total_changed` (nothing placed; session returns to ready; UCP refusal renders the refreshed checkout, ACP returns `400`).

## Legal document consent

`checkout.Present` reads the store's terms and privacy pages (`django.CheckoutConsentSlugs`) concurrently (`django.Client.ContentPages`) in the store's default language whenever an open checkout holds no accepted versions (`Shown.accepted`).

- Record each page's `contentHashes` entry in `Shown.Legal` (never cached). Later renders keep those recorded versions so background reads never silently accept an edited policy.
- Missing (`404`) or untranslated pages record no version (retried on the next render); unreadable pages or missing `contentHashes` fail the render as `unavailable`.
- `Flow.admit` refuses missing versions (`ErrTermsNotShown`) or unavailable texts (`django.ErrLegalDocumentUnavailable`).
- `Flow.place` sends `legalDocuments` as a list. On Django `409` `legal_document_changed` or `legal_document_unavailable`, nothing is placed and the session clears its recorded versions so the next render presents the current texts. (A brief cache-purge window exists on storefront `page_config` after an edit.)

## Destination refusals

- Home delivery sends one street line (`Fulfillment.Street`, split by Django) plus `AddressLine2`. Pickup sends `Fulfillment.PickupPoint` with no address or region.
- Django destination refusals (`django.DestinationRefusedError`) are stored on `Session.DestinationRefused` (`NeedDestination` in `Session.Missing`) so the checkout reads not ready until `Session.Deliver` changes the destination.
- Refused regions (`region_not_served`, `region_required`) are re-evaluated by `ResolveRegion`, which also refuses countries with no served regions (`country_not_served`).

## Single-checkout cart ownership

Two live sessions on one cart could place two orders because Django keeps the cart while an online order awaits payment.

- **Ownership record**: `ag:{schema}:checkoutcart:{cartId}` names the holding session. `Store.Create` writes the session and claims the cart atomically in `saveScript` when unheld or when the holder read via `Store.HolderOf` is free (`CartHolder.Free`: absent, canceled, or completed); otherwise it returns `ErrCartHeld`.
- **Lifecycle**: saves refresh the record's TTL to match the session (and recreate it if lost); terminal deletes and `Store.Discard` delete it only while it still names that session.
- **Unreadable holders (`CartHolder.Unread`)**: a cart record pointing to a session this release cannot read (for example, during a key-version rollout) holds the cart until the record expires (`errCartUnread`). `HolderOf` re-reads the cart record on a missing session to distinguish expiry from a concurrent takeover.
- **Line sync**: `SyncCartLines` (`PUT /cart/item`) replaces all cart lines in one call (before writing discount codes), sending surface `attribution` (Django records it only on empty carts). Updates re-check `Store.Current` before writing to the cart; `expectedCartDigest` is the real fence against concurrent completion. Creates mint a guest cart first (`GetCart`) so writes are throttled per cart, not per shared platform IP.
- **UCP `cart_id` creates (`mcpsrv.createFromCart`)**: canonicalize UUIDs (`CanonicalCartID`), settle region/payment first, then check the holder. An open UCP checkout belonging to the same caller is canceled under its lock (`supersede`) and replaced; if the new create fails later, it is discarded (`handlers.discard`) leaving no checkout. Holders with pending/unpaid orders or owned by another protocol/signer return `conflict` (`errCartOrderPending`, `errCartOrderUnpaid`, `errCartElsewhere`). Retries on holder churn cap at `cartCreateRounds` (`errCartBusy`). Never return an existing checkout on create.
- **Unpaid online orders**: if a holder awaits payment, `orderCanceled` checks Django (`PlacedOrder`). If Django canceled the unpaid order, the old session is canceled so the shopper can check out again. Unreachable orders return `unavailable`; paid orders without an arrived event or in-progress canceled orders fail closed.
- **Lost Redis records**: every `Store.Load` touches the cart record, and Django's `CodeCartHasUnpaidOrder` (`ErrCartHasUnpaidOrder`) blocks duplicate agent orders if Redis lost the record (UCP `cartOrderUnpaidErr`, ACP `400` `cart_has_unpaid_order`).
- **Gone carts (`ErrCartGone`)**: a cart Django no longer serves (emptied by an order or merged on sign-in, detected via `django.CartGone`) answers `not_found` (`errCheckoutCartGone` / `msgCartGone` / `cartIDGone`), warning that an order may exist — never "retry" or "start a new one".

## Order events (`Flow.ApplyOrderEvent`)

- Terminal checkouts ignore events.
- If the session names no order yet, read the order by the event's UUID (vouched by the order link) to record its ID and `PlacedAt` (if Django no longer has the order, log warn, answer `204`, and do not complete). `Store.IndexOrder` (`ag:{schema}:cs:v10:{id}:order`) supports `Flow.PlacedOrder` for unsaved-session calls (`placedUnsavedErr`, `writePlacedUnsaved`).
- `Session.FollowOrder` moves awaiting-payment sessions to `canceled` (when order canceled) or `completed` (when paid), and in-progress sessions to `completed` when paid. Terminal sessions never move.
- Runs without the session lock; compare-and-set conflicts return `503` so Django's outbox retries.
