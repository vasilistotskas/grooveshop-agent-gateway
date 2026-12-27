package django

import (
	"maps"
	"slices"
)

// Upstream enum values the gateway branches on. They mirror Django's
// pay_way provider codes, shipping provider codes and
// order.enum.status (OrderStatus, PaymentStatus); a rename there is a
// contract change that lands here, in one place.
const (
	OrderStatusCanceled     = "CANCELED"
	PaymentStatusFailed     = "FAILED"
	PaymentStatusProcessing = "PROCESSING"
	PaymentStatusRefunded   = "REFUNDED"
	PaymentStatusPartRefund = "PARTIALLY_REFUNDED"
	ProviderVivaWallet      = "viva_wallet"
	ProviderCashOnDelivery  = "cash_on_delivery"
	ShippingProviderACS     = "acs"
	ShippingProviderBoxNow  = "boxnow"
	ShippingKindPickupPoint = "pickup_point"
	PaymentStatusCompleted  = "COMPLETED"
)

// The units of a pack and of a price per unit the feeds convert
// (Django's product.enum.unit). A wash and a dose have no counterpart in
// any converted unit, so they are not named here.
const (
	UnitGram        = "g"
	UnitKilogram    = "kg"
	UnitMillilitre  = "ml"
	UnitLitre       = "l"
	UnitMetre       = "m"
	UnitSquareMetre = "m2"
	UnitCubicMetre  = "m3"
	UnitPiece       = "piece"
)

// ChargedPaymentStatuses are the payment states in which the buyer's
// money was taken, kept or refunded since (Django's
// CHARGED_PAYMENT_STATUSES).
var ChargedPaymentStatuses = []string{
	PaymentStatusCompleted, PaymentStatusRefunded, PaymentStatusPartRefund,
}

// The codes of Django's 400 refusing a payment link for an order
// (order/views/order.py, _payment_start_refusal): its payment window has
// run out, or it is paid or no longer open for payment. Both are final
// for that order.
const (
	CodePaymentWindowExpired = "payment_window_expired"
	CodeOrderNotPayable      = "order_not_payable"
)

// CodeCartNotFound is the `code` of Django's 404 for a cart it does not
// have (cart/views/cart.py). A 404 without it is another refusal, such as
// a feature gate's bare NotFound.
const CodeCartNotFound = "cart_not_found"

// CodeCartLineLimit is the `code` of Django's 400 refusing a cart more
// different products than it may hold (cart/limits.py). AddCartItem and
// ReplaceCartLines report it as a *CartLineLimitError.
const CodeCartLineLimit = "cart_line_limit"

// The codes a line of a cart's whole list is refused with (cart/lines.py),
// each on the line's `product` or its `quantity`. A product named twice
// and a quantity below one are refused too, but no list the gateway sends
// holds either (checkout.MergeLines). ReplaceCartLines reports them in a
// *CartLinesRefusedError.
const (
	CodeInsufficientStock   = "insufficient_stock"
	CodeProductUnavailable  = "product_unavailable"
	CodeProductDoesNotExist = "does_not_exist"
	CodeQuantityTooLarge    = "quantity_too_large"
)

// ReasonCouponInvalid is the `reason` of Django's 400 for a coupon code it
// does not have (promotion.enum, CouponRejectionReason.INVALID).
const ReasonCouponInvalid = "discount_code_invalid"

// CodeCartHasUnpaidOrder is the `code` of Django's 400 refusing an agent's
// order from a cart whose earlier order still awaits its online payment
// (order/views/order.py, CartHasUnpaidOrderError). CreateOrder reports it
// as ErrCartHasUnpaidOrder.
const CodeCartHasUnpaidOrder = "cart_has_unpaid_order"

// CodeTotalChanged is the `code` of Django's 409 refusing an order whose
// expectedTotal is not the amount due it computes now
// (order/enum/create_error.py). CreateOrder reports it as
// ErrTotalChanged.
const CodeTotalChanged = "total_changed"

// CodeStreetNumberMissing and CodeStreetNumberIsPostcode are two codes of
// Django's refusal of an order's street line, on `street`, that the
// gateway words for itself: no house number can be split from it, or the
// number split is a postcode (core/validators/address.py); every refusal
// on `street` is the line's. CodePickupPointUnknown,
// CodePickupPointInAnotherCountry and CodePickupPointRequired refuse a
// pickup-point order's point, on the carrier's location field: one its
// catalogue does not hold active, even once resynced; one in another
// country than the order's; none (order/serializers/order.py,
// shipping.services.deliverable_pickup_point); a BOX NOW locker on the
// live network without a compartment of the cart's size, or whose sizes
// are not known yet (shipping.interfaces.PickupPointUnfit).
// CodeRegionNotServed refuses a home delivery's region, on `regionId`: the
// store delivers home elsewhere in the country, but its shipping zones do
// not reach that region (shipping/zones.py, destination_errors), and
// CodeRegionRequired one without a region in a country that has some
// (core/validators/address.py). CreateOrder reports each as a
// *DestinationRefusedError. CodeCountryNotServed is Django's code for a
// saved address in a country no home delivery reaches: an order's is
// shipping_unavailable, so here it is the checkout's own
// (checkout.ResolveRegion).
const (
	CodeStreetNumberMissing         = "street_number_missing"
	CodeStreetNumberIsPostcode      = "street_number_is_postcode"
	CodePickupPointUnknown          = "pickup_point_unknown"
	CodePickupPointInAnotherCountry = "pickup_point_in_another_country"
	CodePickupPointRequired         = "pickup_point_required"
	CodePickupPointTooSmall         = "pickup_point_too_small"
	CodePickupPointSizeUnknown      = "pickup_point_size_unknown"
	CodeRegionNotServed             = "region_not_served"
	CodeRegionRequired              = "region_required"
	CodeCountryNotServed            = "country_not_served"
)

// CodeCartChanged is the `code` of Django's 409 refusing an order whose
// expectedCartDigest is not the digest of the cart it would be made of
// now (order/enum/create_error.py). CreateOrder reports it as
// ErrCartChanged.
const CodeCartChanged = "cart_changed"

// CodeLegalDocumentChanged is the `code` of Django's 409 refusing an
// order whose legalDocuments name a version of a checkout legal text
// that is no longer the one in force (order/enum/create_error.py; its
// error.type is invalid_order_data). CreateOrder reports it as
// ErrLegalDocumentChanged.
const CodeLegalDocumentChanged = "legal_document_changed"

// CodeLegalDocumentUnavailable is the `code` of Django's 409 refusing an
// order because a checkout legal text has no published text in the
// order's language (page_config.models.LegalDocumentUnavailableError).
// CreateOrder reports it as ErrLegalDocumentUnavailable.
const CodeLegalDocumentUnavailable = "legal_document_unavailable"

// CodePayWayUnavailable is the `code` of Django's 400 refusing a pay way
// the store does not offer for the chosen delivery (cart/views/cart.py).
const CodePayWayUnavailable = "pay_way_unavailable"

// CodePayWayNotFound is the `code` of Django's 404 for a pay way it does
// not have (cart/views/cart.py).
const CodePayWayNotFound = "pay_way_not_found"

// CodeCartEmpty is the `code` of Django's 400 refusing to price or order
// a cart with no lines.
const CodeCartEmpty = "cart_empty"

// The codes of Django's 400 refusing a delivery that cannot be priced for
// a cart (shipping/enum/refusal.py, ShippingRefusal): the store does not
// ship that way to the country, or ships that way to the country but not
// to the region (the region's shipping zone has no such rate), or the
// cart does not fit it.
const (
	CodeShippingUnavailable       = "shipping_unavailable"
	CodeShippingRegionUnavailable = "shipping_region_unavailable"
	CodeShippingParcelTooLarge    = "shipping_parcel_too_large"
	CodeShippingWeightExceeded    = "shipping_weight_exceeded"
)

// AgentProtocolMCP is the attribution agentProtocol (Django's
// AGENT_PROTOCOLS) of a cart an agent fills through the /mcp commerce
// tools. A UCP or ACP checkout sends its own protocol
// (checkout.ProtocolUCP, checkout.ProtocolACP).
const AgentProtocolMCP = "mcp"

// Settlement values, mirroring Django's “pay_way.enum.settlement
// .PaySettlement“. This is how the money changes hands, and it is the
// authoritative discriminator — the “isOnlinePayment“ /
// “requiresConfirmation“ booleans this gateway used to branch on are
// deprecated mirrors upstream, scheduled for removal.
//
// That removal is exactly why they are gone from here. A bool absent
// from a JSON payload decodes to “false“, indistinguishable from a
// real “false“ (Go's encoding/json cannot tell the two apart, in v1
// or v2), so the day the columns dropped every pay way would silently
// have read "offline": online-only methods offered to agents as
// collect-on-delivery instruments, and card payments routed down the
// offline completion path. A settlement that is absent or unrecognised
// is instead neither online NOR collected-later, so every caller that
// branches on it fails closed.
const (
	SettlementOnline          = "online"
	SettlementCourierCash     = "courier_cash"
	SettlementCarrierTerminal = "carrier_terminal"
	SettlementOfflineTransfer = "offline_transfer"
)

// Localized picks the tenant's locale from a parler translations map,
// falling back to the alphabetically first language present so a
// product with no translation in the store's default locale still
// renders a name — deterministically, whichever pod answers.
func Localized[T any](translations map[string]T, locale string) T {
	if v, ok := translations[locale]; ok {
		return v
	}
	for _, k := range slices.Sorted(maps.Keys(translations)) {
		return translations[k]
	}
	var zero T
	return zero
}
