# Delivery in a UCP checkout

How the spec's fulfillment extension carries a store's delivery: an address and a carrier, or a pickup point.
Read it before you change `internal/ucp/fulfillment.go` (the answer), `UCPCheckoutIn.delivery` in
`internal/mcpsrv` (the request) or `find_pickup_points`.

What happens when Django refuses a delivery is in
[checkout-pricing.md](checkout-pricing.md#a-delivery-the-store-refuses).

## One method for the whole cart

The store delivers a cart one way. So a checkout has at most two methods, and the chosen one holds every line
in `line_item_ids`.

| | `shipping` | `pickup` |
|---|---|---|
| Place | `methods[0]` | `methods[1]` |
| Listed | Always | When the store delivers this cart to pickup points in the country, or the checkout chose it |
| Destination | The platform writes one address (`shipping_address`) | The platform selects one of the store's points, and never writes one (`business_location`) |
| Group | `parcel` | `pickup_parcel`, once a point is selected |

- With nothing chosen, `shipping` holds the lines.
- A request chooses by sending only one method, or by naming the lines in one of two. Two methods that both
  name no lines choose none.
- An update may name a method by its `id` instead of its `type` (`mcpsrv.methodType`).
- A placed order lists no options.

## Shipping

- `street_address` is the one street line, with the house number after the street. Django splits it.
  `extended_address` is the order's `addressLine2`.
- `address_region` names a region the store delivers to at home (`checkout.ResolveRegion`).
- Contact members of the address are not read. The order's contact is `buyer`.
- A request that selects `shipping_address` and writes no destination keeps the stored address.
- The options are the carriers that deliver this cart home, as Django quotes them
  (`Pricing.ShippingOptions`). They are listed once the country is known. Each `id` is the provider code, with
  its price as a `total`.
- `selected_option_id` chooses one, and is null until then.
- While pickup is chosen, the group holds no lines.

## Pickup

- A point's id is opaque to a platform (`ucp.PickupLocation.DestinationID`). It is the carrier, the point's
  own country and the carrier's ids, each query-escaped, joined by colons. `ucp.ParsePickupLocation` reads it
  back, and refuses a country that is not two upper-case letters.
- The branch of an ACS station may be blank.
- Accept a valid id that this checkout never listed, such as a `destinationId` from `find_pickup_points`. The
  spec takes "any stable, Business-scoped ID".
- The network of the selected point is the group's one option, and it is selected.
- A pickup order carries no address and no region. Django delivers it to the point's address.

### Which points are listed

1. The selected point.
2. Up to five ACS points near the buyer, when the checkout knows a postal code and a country.

- Where the buyer is comes from `checkout.context` (`address_country`, `postal_code`), kept as
  `Session.Locality` when omitted. A country that is not two letters is ignored, because the spec makes it a
  hint.
- The points are searched in the country the options are priced for, with one `AcsNearestStations` call per
  render. A call that fails is a `warning`, `pickup_points_unlisted`, never a failed render.
- BOX NOW finds its lockers only from a street. So only `find_pickup_points` lists them.

### The name and address of a point

`handlers.applyPoint` reads them from the store's catalogue once, when the point is chosen.

- Always send the branch for an ACS station. Its area code alone names every Smartpoint of the area.
- A point that the catalogue does not hold is still taken, because the catalogue syncs daily. It is named by
  its carrier and id, and Django decides at the order.
- So is one the catalogue holds without a name, because the spec requires a name.

## What a request may not send

Each of these is refused, and nothing of the request is applied, the buyer included:

- A method type other than `shipping` and `pickup`, or a method with neither `type` nor `id`.
- A method `id` the store never gave, or one that contradicts its `type`.
- Two methods of one type, or two that both name lines.
- A second destination or a second group.
- A destination id the store never gives, or one that is not the destination written.

## What is missing, and where

What a checkout still needs is a `recoverable` `error` with the code `missing` (`ucp.missing`). Its path names
only a member that the checkout renders, or the `address_region` to add to a rendered destination.

| Missing | Path |
|---|---|
| The buyer | `$.buyer` |
| The address | `$.fulfillment.methods[0].destinations` |
| The region | `….methods[0].destinations[0].address_region` |
| The carrier | `….methods[0].groups[0].selected_option_id` once the group is rendered, else `$.fulfillment.methods[0]` |
| The pickup point | `….methods[1].selected_destination_id` |
| The payment method | `$.payment` |
| A delivery, when the extension was not negotiated | `$.fulfillment` |

## A refused delivery, and where it is said

The quote refuses the chosen delivery with its own code:

| Chosen | Path | What corrects it |
|---|---|---|
| A carrier | `….methods[0].groups[0].selected_option_id` | Another option |
| A pickup point | `….methods[1].selected_destination_id` | Another point, or shipping |
| A region that no carrier delivers to | `….destinations[0].address_region` | Another region |

Django refuses the destination when the order is placed. Then the complete is refused with Django's code and
nothing is placed. The checkout reads `incomplete` with that code until the destination changes:

| Code | Path |
|---|---|
| `street_number_missing`, `street_number_is_postcode` and any other refusal of `street`, except a street not sent | `….destinations[0].street_address` |
| `region_not_served`, `region_required` | `….destinations[0].address_region` |
| `country_not_served`, the gateway's own | `….destinations[0].address_country` |
| `pickup_point_unknown`, `pickup_point_in_another_country`, `pickup_point_required` | `….methods[1].selected_destination_id` |

The gateway reads these from the `fields` of Django's answer, whatever the body's own code is
(`django.DestinationRefusedError`).
