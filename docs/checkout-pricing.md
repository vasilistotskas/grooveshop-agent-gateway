# Checkout totals, legal texts and refused deliveries

How a checkout gets its total, why its order is placed at exactly that total, and what happens when the
store refuses a choice. Read it before you change `ComputePricing`, `Session.Shown`, the legal texts or how
a delivery is set.

The short rules are in `.claude/rules/checkout.md`. Placing the order is in
[checkout-completion.md](checkout-completion.md).

| File in `internal/checkout` | Holds |
|---|---|
| `pricing.go` | The quote, and the choices the store refuses |
| `legal.go` | `Present`: the render of an open checkout, with the legal texts it links |
| `session.go` | `Shown`, `Show`, `Deliver`, `Missing` |
| `store.go` | `StoreShown` |
| `region.go`, `discounts.go`, `payways.go` | The region, the discount codes, the pay ways of a delivery |

## Every total is Django's quote

`checkout.ComputePricing` renders a checkout without an order from one `POST /cart/quote`
(`django.Client.Quote`).

- Send the quote the very choices the order will be placed with (`QuoteRequest`): delivery, pay way, region,
  email.
- Take the lines, every amount, the verdict on each coupon and `cartDigest` from that one answer. Never read
  the cart beside it: one render must show one snapshot.
- Never add up an amount in the gateway. Free thresholds, a promotion's free delivery, weight and parcels
  are Django's. Only a checkout that has not chosen both a delivery and a pay way shows the sum of the rows
  the quote priced, and no order is placed at that.
- `cartDigest` is Django's opaque digest of what the order would be made of: the lines, the promotions, the
  delivery. It leaves out the pay way, whose fee is in the expected total.
- A quote that cannot be read is an error, never a total with a row missing. So is a quote in another
  currency than the store's, and one that prices a delivery without a `cartDigest`. UCP answers
  `unavailable` with `retryAfterSeconds`, ACP 503.
- Once the order exists, the totals come from the order, because Django deletes the cart with it.

## A choice the store refuses is named, not priced

The refused choice is left out, and the rest is quoted again. The open checkout is then not ready (UCP
`incomplete`, ACP `not_ready_for_payment`), with an error that names what to correct.

| The store refuses | Django's codes | Recorded in |
|---|---|---|
| The delivery | `shipping_unavailable`, `shipping_region_unavailable`, `shipping_weight_exceeded`, `shipping_parcel_too_large` | `Pricing.DeliveryRefused` |
| The pay way | `pay_way_unavailable`, `pay_way_not_found` | `Pricing.PayWayRefused` |
| An attached coupon that blocks the order | The quote's `BlockingCoupon`. Its discount is already left out | `Pricing.CouponRefused` |
| Other data, such as the email | Any other validation refusal. Only the cart is priced | `Pricing.InputRefused` |
| An empty cart | Nothing is priced. `missing` at `$.line_items`, and a complete is refused before its order | `Pricing.CartEmpty` |

- A home address names its region in the quote before its carrier is chosen, and after one was refused. So
  the options and their prices are those of the region's shipping zone. Only a region that the store refuses
  as data is left out.
- When no carrier delivers to the region (`Pricing.RegionUnreached`), name the refusal at the region, not at
  the delivery option.

## What was shown is stored

The order is placed at the total the buyer saw. So each render of an open checkout records in
`Session.Shown` what it publishes: the total, the cart digest and the versions of the legal texts. The same
total of another cart is a change too.

- Store it through `Store.StoreShown`, or with the session on a create. A write that ignored
  the lock would make the save of a running update or completion fail.
- A call that took the lock says so in its context (`SessionLock.Held`). The save script then looks at the
  lock's holder in the step that writes. A lock that lapsed and is another call's by then is `ErrLocked`.
- A read holds no lock, so it takes it for the write. An update or completion that arrives meanwhile is
  answered busy: ACP 409, UCP `errCheckoutBusy`, or `errUpdatedUnshown` for an update already stored.
- **Never publish a changed total that could not be stored.** Its order would be placed at the one stored
  before. Answer busy (the lock is held), changed (stored since) or unavailable (Redis failed).
- An open checkout that other requests keep storing is answered as changed (UCP `conflict`), never as a
  placed order.
- An ACP `HEAD` renders like a `GET` but sends no body. It stores nothing, because nobody saw the total.

## The order is placed only at what was shown

`Flow.admit` refuses before any order is sent:

| Error | Cause | Correction |
|---|---|---|
| `ErrTotalNotShown` | No stored render showed a total with its digest | Read the checkout, then complete |
| `ErrChoiceRefused` | The quote refuses a choice now, whatever the stored status says | Change the choice |
| `ErrTermsNotShown` | The stored render recorded no versions of the legal texts | Read the checkout, then complete |
| `django.ErrLegalDocumentUnavailable` | The store has no text in the checkout's language | None. The store can take no order |

The first three are `ErrNotReady` too.

`Flow.place` sends `expectedTotal`, `expectedCartDigest` and `legalDocuments`. Django checks the cart first,
then the total:

| Django answers 409 | Meaning |
|---|---|
| `cart_changed` (`django.ErrCartChanged`) | The cart is another than the one shown |
| `total_changed` (`django.ErrTotalChanged`) | The amount due is another |

- Either way nothing was created. The checkout is stored ready again, and the key keeps the refusal.
- UCP's refusal shows, and stores, the total and cart now. ACP's 400 shows none, and the next read does.
- So no order is ever placed at a total or from a cart that its checkout did not show, a retry with the same
  key included.
- This also covers an update that outlived its lock under a running completion. Its cart writes change the
  cart after the render whose digest the completion sends.
- The digest holds no pay way. So a UCP complete that names the checkout's first payment method is placed
  from the cart shown too.

## The legal texts an order accepts

Every checkout answer links the store's terms and privacy policy, and completing it is the buyer's
acceptance. The order must therefore accept exactly the texts that were linked.

- `checkout.Present`, through which both surfaces render, reads the two pages (`django.CheckoutConsentSlugs`)
  when the open checkout holds no versions an order can accept (`Shown.accepted`).
- It reads them in the store's default language, which the links and the order use too. It records each
  page's `contentHashes` entry in `Shown.Legal`.
- Read them from Django when the render happens, never from a cache. Both pages are read at once
  (`django.Client.ContentPages`).
- **A later render keeps the versions recorded first.** An agent's background read, which the buyer may never
  have seen, must not make the order accept a text edited since.

| The page | The render |
|---|---|
| Missing (404), or without a text in that language | Records it without a version, which no order accepts. The next render reads it again |
| Cannot be read, or comes without `contentHashes` | Fails as unavailable |

`legalDocuments` is always a list. Django refuses it with 409 and creates nothing:

| Code | The gateway |
|---|---|
| `legal_document_changed` (`ErrLegalDocumentChanged`) | Stores the checkout ready, without its recorded versions. A complete before the next render is `ErrTermsNotShown`. The next render presents and stores the texts in force |
| `legal_document_unavailable` (`ErrLegalDocumentUnavailable`) | The same, and the answer says not to complete again |

- UCP's refusal is that next render, with Django's code first (`legalChangedErr`, `legalUnavailableErr`). ACP
  answers 400 with the code.
- **Known gap.** A link leads to the storefront's cached page. Shortly after an edit, before Django's purge
  of the storefront's `page_config` cache lands, a buyer can read the old text while the render records the
  new one. The gateway cannot close that window.

## A delivery the store refuses

- A home delivery is one street line with the house number after the street (`Fulfillment.Street`), and
  `AddressLine2`. Never send a street number of its own: Django splits the line.
- A pickup is the point (`Fulfillment.PickupPoint`), in the quote and in the order, with no address and no
  region. Django delivers it to the point's address.
- Set a delivery only through `Session.Deliver`. It drops a recorded refusal once the destination changes.

When Django refuses the destination of an order (`django.DestinationRefusedError`), it is stored on the
session (`Session.DestinationRefused`). The checkout then reads not ready until it is corrected.

| Refused | Corrected by |
|---|---|
| A street line Django cannot split, or a point its catalogue does not hold | Another destination |
| A region (`region_not_served`, `region_required`) | Another destination, or `ResolveRegion`, which judges it again by the regions the store serves now |
| A country with no served region (`country_not_served`, the gateway's own refusal) | Another country or a pickup, or the store serving one of its regions |

Never read a country without served regions as a country without regions. Django would price it by the
whole-country zone and then refuse its order.

`Session.Missing` lists what a checkout still needs, as `Need` values. Each surface words and places them
itself.
