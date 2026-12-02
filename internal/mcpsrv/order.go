package mcpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpsig"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// TrackOrderIn opens an order by its number with the email it was placed
// with (a signed-in chat shopper needs no email for their own orders), or
// by its uuid.
type TrackOrderIn struct {
	OrderNumber int64  `json:"orderNumber,omitempty" jsonschema:"the order number the shopper was given, in the order's emails and on their account page"`
	Email       string `json:"email,omitempty" jsonschema:"the email the order was placed with; required with orderNumber, except in the store's own chat for a signed-in shopper's own orders"`
	OrderUUID   string `json:"orderUuid,omitempty" jsonschema:"the order's uuid, when you have it from a checkout or a link in the order's emails; else use orderNumber"`
}

// TrackOrderItem is one order line as it was sold: the name and SKU it was
// sold under, in the order's language, not the product's current ones.
type TrackOrderItem struct {
	Name     string `json:"name"`
	SKU      string `json:"sku,omitempty"`
	Quantity int    `json:"quantity"`
	Total    string `json:"total"`
}

type TrackOrderOut struct {
	OrderNumber   int64            `json:"orderNumber"`
	Status        string           `json:"status"`
	StatusDisplay string           `json:"statusDisplay"`
	PaymentStatus string           `json:"paymentStatus"`
	IsPaid        bool             `json:"isPaid"`
	PlacedAt      string           `json:"placedAt"`
	Items         []TrackOrderItem `json:"items"`
	GrandTotal    string           `json:"grandTotal"`
	// Discount fields mirror the order's pricingBreakdown and are
	// present only when non-zero.
	Discount        string              `json:"discount,omitempty" jsonschema:"promotion/coupon discount included in grandTotal"`
	LoyaltyDiscount string              `json:"loyaltyDiscount,omitempty"`
	GiftCardAmount  string              `json:"giftCardAmount,omitempty" jsonschema:"amount covered by gift cards"`
	Currency        string              `json:"currency"`
	Tracking        *TrackOrderTracking `json:"tracking,omitempty"`
}

// TrackOrderTracking is an order's shipment tracking, once it has one.
type TrackOrderTracking struct {
	Carrier string `json:"carrier"`
	Number  string `json:"number"`
	URL     string `json:"url"`
}

// orderKey is what a track_order call opened an order with.
type orderKey int

const (
	byUUID orderKey = iota
	byNumberAndEmail
	// byOwnNumber is a signed-in chat shopper's number alone: their cart
	// token is the proof, so there is no email to check.
	byOwnNumber
)

// orderNotOpened answers a key that opens no order. Django refuses a guest's
// order once it is too old to open by its uuid or email, so the order may
// well exist; the same words for an unknown id or a wrong email keep that
// from telling a caller which one it holds. A signed-in shopper is never sent
// to sign in, and a store without customer accounts has no sign-in at all.
func orderNotOpened(f django.StoreFeatures, key orderKey, signedIn bool) string {
	if key == byOwnNumber {
		return "none of the shopper's own orders has that number: check it " +
			"against the order's emails; an order placed as a guest opens " +
			"with its number and the email it was placed with"
	}
	what := "that id"
	if key == byNumberAndEmail {
		what = "that number and email"
	}
	if !f.CustomerAccounts || signedIn {
		return "no order can be opened with " + what + ": it may be " +
			"mistyped, or too old to open here; check it against the " +
			"order's emails, then have the shopper contact the store"
	}
	return "no order can be opened with " + what + ": it may be " +
		"mistyped, or too old to open without signing in; check it " +
		"against the order's emails, then have the shopper sign in or " +
		"contact the store"
}

// openOrder reads the order in names, the one way its arguments allow:
// by uuid, or by number with the email it was placed with. A signed-in
// chat shopper's cart token opens their own orders by number alone.
func (h *handlers) openOrder(
	ctx context.Context, t *tenant.Tenant, in TrackOrderIn,
) (*django.OrderTracking, error) {
	lang := django.Language(ctx, t.TenantConfig)
	switch {
	case in.OrderUUID != "" && in.OrderNumber != 0:
		return nil, invalidInput("give orderNumber or orderUuid, not both")
	case in.OrderUUID != "":
		o, err := h.deps.Django.OrderByUUID(ctx, t.Domain, lang, in.OrderUUID)
		if err != nil {
			return nil, upstreamErr(err,
				orderNotOpened(t.Features, byUUID, django.HasCartToken(ctx)))
		}
		return o.Tracking(), nil
	case in.OrderNumber < 0:
		return nil, invalidInput(
			"orderNumber is the positive number the shopper was given")
	case in.OrderNumber == 0:
		return nil, invalidInput("give orderNumber, with the email the " +
			"order was placed with, or orderUuid")
	}
	email := strings.TrimSpace(in.Email)
	if email == "" && !django.HasCartToken(ctx) {
		return nil, invalidInput("ask the shopper for the email the order " +
			"was placed with, then send it with orderNumber")
	}
	o, err := h.deps.Django.LookupOrder(
		ctx, t.Domain, lang, in.OrderNumber, email)
	if err != nil {
		key := byNumberAndEmail
		if email == "" {
			key = byOwnNumber
		}
		return nil, upstreamErr(err,
			orderNotOpened(t.Features, key, django.HasCartToken(ctx)))
	}
	return o, nil
}

func (h *handlers) trackOrder(
	ctx context.Context, _ *mcp.CallToolRequest, in TrackOrderIn,
) (*mcp.CallToolResult, TrackOrderOut, error) {
	var out TrackOrderOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	o, err := h.openOrder(ctx, t, in)
	if err != nil {
		return nil, out, err
	}

	out.OrderNumber = o.ID
	out.Status = o.Status
	out.StatusDisplay = o.StatusDisplay
	out.PaymentStatus = o.PaymentStatusDisplay
	out.IsPaid = o.IsPaid
	out.PlacedAt = o.CreatedAt
	out.GrandTotal = num(o.PricingBreakdown.GrandTotal)
	out.Discount = posNum(o.PricingBreakdown.Discount)
	out.LoyaltyDiscount = posNum(o.PricingBreakdown.LoyaltyDiscount)
	out.GiftCardAmount = posNum(o.PricingBreakdown.GiftCardAmount)
	out.Currency = o.PricingBreakdown.Currency
	out.Items = make([]TrackOrderItem, 0, len(o.Items))
	for _, it := range o.Items {
		out.Items = append(out.Items, TrackOrderItem{
			Name:     it.ProductName,
			SKU:      it.SKU,
			Quantity: it.Quantity,
			Total:    num(it.TotalPrice),
		})
	}
	if td := o.TrackingDetails; td != nil && td.HasTracking {
		out.Tracking = &TrackOrderTracking{
			Carrier: td.ShippingCarrier,
			Number:  td.TrackingNumber,
			URL:     td.TrackingURL,
		}
	}

	trackNote := "No tracking number yet."
	if out.Tracking != nil {
		trackNote = "Track it at " + out.Tracking.URL
	}
	return textResult(
		"Order #%d: %s, payment %s. Total %s %s. %s",
		out.OrderNumber, out.StatusDisplay, out.PaymentStatus,
		out.GrandTotal, out.Currency, trackNote,
	), out, nil
}

// GetOrderIn is the get_order tool's arguments.
type GetOrderIn struct {
	Meta *MetaIn `json:"meta"`
	ID   string  `json:"id"`
}

// canonicalUUID reports whether id is a UUID in the one spelling Django
// gives an order's: the only spelling an order link is keyed by.
func canonicalUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

// errSignatureMissing answers a get_order without a verified platform.
// VerifyPlatformSignature answers such a request before the handler,
// with its 401; this holds it should the tool be reached another way.
var errSignatureMissing = &jsonrpc.Error{
	Code: -32000, Message: ucpSignatureFailed,
	Data: json.RawMessage(`{"code":"` + httpsig.CodeSignatureMissing +
		`","content":"get_order serves a platform by its RFC 9421 ` +
		`signature"}`),
}

// getOrder renders the canonical UCP order object for the platform that
// placed the order: the one whose verified signature created its
// checkout (UCP order capability, Get Order, Authorization: "orders
// originated by the platform"). The order is read with the gateway's
// own credential (django.Client.PlacedOrder), so for as long as the
// order's link is kept, not only as long as a guest's id opens it.
//
// The order's `checkout_id` comes from the gateway's own order link
// rather than from the order payload: nothing upstream records which
// agent session placed an order, and the schema requires the link for
// reconciliation. Any order this platform did not place through a
// checkout it signed is answered as an id that names no order: the
// spec's not_found, the same bytes whichever it is.
func (h *handlers) getOrder(
	ctx context.Context, _ *mcp.CallToolRequest, in GetOrderIn,
) (*mcp.CallToolResult, OrderResult, error) {
	var zero OrderResult
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, zero, err
	}
	signer, signed := signerFrom(ctx)
	if !signed {
		return nil, zero, errSignatureMissing
	}
	lang := django.Language(ctx, t.TenantConfig)
	if err := in.Meta.validate(false); err != nil {
		return nil, zero, err
	}
	neg, err := h.negotiate(ctx, t, in.Meta, h.linksFor(ctx, t).Home())
	if err != nil {
		return nil, zero, err
	}
	if !neg.Has(ucp.CapabilityOrder) {
		return nil, OrderResult{failure: ucp.CapabilitiesIncompatible(
			h.linksFor(ctx, t).Home())}, nil
	}
	if in.ID == "" {
		return nil, zero, errIDRequired
	}
	notFound := OrderResult{failure: ucp.OrderNotFound(
		neg.Declaration(ucp.CapabilityOrder))}

	// A link is keyed by the order's uuid; an id of any other form names
	// none, and builds no key.
	if !canonicalUUID(in.ID) {
		return nil, notFound, nil
	}
	link, err := h.deps.Checkout.OrderLinkFor(ctx, t.SchemaName, in.ID)
	switch {
	case errors.Is(err, checkout.ErrNotFound):
		return nil, notFound, nil
	case err != nil:
		return nil, zero, errCheckoutUnavailable
	case link.Platform == "" || link.Platform != signer:
		return nil, notFound, nil
	}

	order, err := h.deps.Django.PlacedOrder(ctx, t.Domain, lang, in.ID)
	if errors.Is(err, django.ErrNotFound) {
		return nil, notFound, nil
	}
	if err != nil {
		return nil, zero, upstreamErr(err,
			"the store could not read the order; retry shortly")
	}
	out, err := ucp.BuildOrder(t, h.linksFor(ctx, t), order,
		link.CheckoutID,
		neg.Declaration(ucp.CapabilityOrder))
	if err != nil {
		return nil, zero, err
	}
	return nil, OrderResult{order: out}, nil
}
