package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/money"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// PricedLine is one line with amounts in ISO 4217 minor units. LineID is
// its cart item, or, once the order is placed, its product, as get_order
// names the line.
type PricedLine struct {
	LineID     int64
	ProductID  int64
	Title      string
	ImagePath  string
	Quantity   int
	UnitMinor  int64
	TotalMinor int64
}

// PricedDiscount is one discount on the cart: an offer's share of
// DiscountTotal (Code empty for an automatic promotion), or an attached
// coupon whose benefit is not money — free shipping or a gift — at 0.
type PricedDiscount struct {
	PromotionID int64
	Name        string
	Code        string
	Amount      int64
}

// Pricing is the protocol-neutral totals breakdown both the UCP and ACP
// renderers serialize. Amounts are minor units. Before an order exists
// every amount is Django's checkout quote (django.Client.Quote), the one
// computation order creation runs; the gateway adds nothing up of its
// own except the total of a checkout that has not chosen everything yet:
// the rows the quote priced.
//
// DiscountTotal is what promotions and the applied coupon take off; the
// product-markdown saving is already in the line prices and is no row
// here: one would count it twice.
//
// Discounts says which offer earned what, so no coupon is credited with
// an automatic promotion's money; RefusedCoupons are the attached codes
// the store refuses now (an item left the cart, a better offer won), in
// the ACP rejection vocabulary.
type Pricing struct {
	Lines          []PricedLine
	ItemsSubtotal  int64
	DiscountTotal  int64
	Discounts      []PricedDiscount
	RefusedCoupons []DiscountRejection
	DeliveryFee    int64
	HasDelivery    bool
	PaymentFee     int64
	HasPaymentFee  bool
	Total          int64
	// Currency is the ISO 4217 code of every amount.
	Currency string
	// CartDigest is the quote's digest of what the order would be made of
	// (django.Quote.CartDigest: the lines, the promotions, the delivery;
	// not the pay way): empty until a delivery is priced, and once an
	// order exists.
	CartDigest string
	// CartEmpty is the store's refusal to price a cart that holds nothing:
	// every amount is 0, and nothing can be ordered until it holds a line.
	CartEmpty *Refusal
	// DeliveryRefused and PayWayRefused are the checkout's choices the
	// store no longer takes for this cart (it does not ship that way, no
	// carrier reaches the region, the
	// cart outgrew the carrier, the pay way is not offered for the
	// delivery or no longer exists), left out of the price. The checkout
	// must choose again.
	DeliveryRefused *Refusal
	PayWayRefused   *Refusal
	// CouponRefused is the attached coupon order creation refuses the
	// cart for (Quote.BlockingCoupon): its discount is not in the price,
	// and the code must be removed before the order.
	CouponRefused *Refusal
	// InputRefused is the store's refusal of the checkout's other data
	// (an email it does not take, a country or kind it does not know):
	// only the cart is priced, and the checkout must correct it.
	InputRefused *Refusal
	// ShippingOptions is every delivery the store offers to the
	// checkout's country, and home to its region once it names one, at
	// the price this cart would be charged for it; nil without a country,
	// and once an order exists.
	ShippingOptions []django.QuoteShippingOption
	// PayWay is the pay-way the buyer selected, or nil when none is
	// selected yet, the store refused it, or the lookup failed. Callers
	// deciding whether an agent can settle a checkout unaided MUST read
	// this rather than the store's advertised set: the selection is the
	// authoritative fact for THIS checkout.
	PayWay *django.PayWay
	// Order is the placed order the totals were read from, nil before
	// one exists: a placed checkout's status and expiry are its order's
	// (Session.FollowOrder, Session.AwaitDecision).
	Order *django.Order
	// Legal is the version of each checkout legal text the render links,
	// read by Present for an open checkout; nil from ComputePricing alone.
	Legal []ShownText
}

// Refusal is a choice the store refused, by Django's code and its own
// sentence in the request's language.
type Refusal struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// Refused is the empty cart, or the first of the checkout's choices or data
// the store refuses for it, nil when it refuses none: an order cannot be
// placed until it is corrected.
func (p *Pricing) Refused() *Refusal {
	for _, r := range []*Refusal{
		p.CartEmpty, p.DeliveryRefused, p.PayWayRefused, p.CouponRefused,
		p.InputRefused,
	} {
		if r != nil {
			return r
		}
	}
	return nil
}

// ComputePricing renders a checkout from Django's quote: its lines and
// every amount come from that one answer, so the lines, the total and the
// cart digest are one snapshot of the cart. Money totals are never
// computed by the gateway: what the checkout shows is what Django charges.
//
// A choice the store refuses (Pricing.DeliveryRefused, PayWayRefused) is
// left out and the rest is priced. A quote that cannot be read is an
// error: a checkout never shows a total that leaves out a row it could
// not price. A cart Django no longer serves is ErrCartGone.
//
// Once an order exists it is what the buyer bought, and Django deletes the
// cart with it (on payment, for an online method), so the totals come from
// the order.
func ComputePricing(
	ctx context.Context, dj *django.Client, t *tenant.Tenant, s *Session,
) (*Pricing, error) {
	if s.OrderUUID != "" {
		return orderPricing(ctx, dj, t, s.OrderUUID)
	}

	p := &Pricing{}
	q, err := p.quote(ctx, dj, t, s)
	if django.CartGone(err) {
		return nil, fmt.Errorf("%w: %w", ErrCartGone, err)
	}
	if err != nil {
		return nil, err
	}
	// Every amount is labelled with the store's currency: a quote in
	// another is a store whose settings disagree, and is not shown.
	if q.Currency != t.DefaultCurrency || (q.ExpectedTotal != nil &&
		q.ExpectedTotal.Currency != t.DefaultCurrency) {
		return nil, fmt.Errorf("checkout: the store quotes %s, "+
			"its checkout shows %s", q.Currency, t.DefaultCurrency)
	}
	if err := p.addQuote(q); err != nil {
		return nil, err
	}
	// A region the store stopped serving before a carrier was chosen:
	// there is none to choose.
	if p.DeliveryRefused == nil && s.Fulfillment.Kind == "" &&
		p.RegionUnreached(s) {
		p.DeliveryRefused = &Refusal{
			Code: django.CodeShippingRegionUnavailable}
	}
	if s.PayWayID > 0 && p.PayWayRefused == nil {
		// Whether the agent can settle the checkout is the pay way's
		// settlement, which the quote does not carry.
		if pw, err := dj.PayWayByID(
			ctx, t.Domain, t.DefaultLocale, s.PayWayID,
		); err == nil {
			p.PayWay = pw
		}
	}
	return p, nil
}

// QuoteRequest is the quote of what the session has chosen: the very
// choices its order is placed with (Flow.place), the email included,
// since a promotion may depend on the buyer, and the pickup point, which
// the quote's cart digest covers. A home address names its region before
// its carrier is chosen too: the options and their prices are those of
// the region's shipping zone.
func QuoteRequest(s *Session) django.QuoteRequest {
	f := s.Fulfillment
	r := django.QuoteRequest{
		PayWayID:  s.PayWayID,
		CountryID: f.CountryCode,
		Email:     s.Buyer.Email,
	}
	if f.CountryCode != "" && !f.Pickup() {
		r.RegionID = f.RegionID
	}
	if f.Kind != "" && f.CountryCode != "" {
		r.ShippingKind = f.Kind
		r.ShippingProviderCode = f.ProviderCode
		r.PickupPoint = f.PickupPoint()
	}
	// Without a delivery country, the options are listed for where the
	// buyer is.
	if r.CountryID == "" {
		r.CountryID = s.Locality.CountryCode
	}
	return r
}

// quote asks Django what the session's choices cost. A choice the store
// refuses is recorded on p and dropped, and the rest quoted again: the
// pay way is judged first, against the delivery, so at most both are.
// Any other refusal of the session's data leaves only the cart to price,
// with the options of the place, as far as the store takes it.
// An empty cart (CartEmpty) has nothing to price.
func (p *Pricing) quote(
	ctx context.Context, dj *django.Client, t *tenant.Tenant, s *Session,
) (*django.Quote, error) {
	req := QuoteRequest(s)
	for {
		place := django.QuoteRequest{
			CountryID: req.CountryID, RegionID: req.RegionID,
		}
		q, err := dj.Quote(ctx, t.Domain, t.DefaultLocale, s.CartID, req)
		if err == nil {
			return q, quoted(req, q)
		}
		apiErr, ok := errors.AsType[*django.APIError](err)
		if !ok {
			return nil, err
		}
		refusal := &Refusal{Code: apiErr.Code, Detail: apiErr.Detail}
		switch {
		case payWayRefusal(apiErr.Code) && req.PayWayID > 0:
			p.PayWayRefused = refusal
			req.PayWayID = 0
		case shippingRefusal(apiErr.Code) && req.ShippingKind != "":
			p.DeliveryRefused = refusal
			// The region is kept: the options left are its own.
			req.ShippingKind, req.ShippingProviderCode = "", ""
			req.PickupPoint = django.PickupPoint{}
		case apiErr.Code == django.CodeCartEmpty:
			p.CartEmpty = refusal
			return &django.Quote{ItemsSubtotal: "0", DiscountTotal: "0",
				Currency: t.DefaultCurrency}, nil
		// The place is kept, so its deliveries stay listed, unless the
		// region, then the country, is what the store refuses.
		case errors.Is(err, django.ErrValidation) && req != place:
			p.InputRefused = refusal
			req = place
		case errors.Is(err, django.ErrValidation) && req.RegionID != "":
			p.InputRefused = refusal
			req.RegionID = ""
		case errors.Is(err, django.ErrValidation) && req.CountryID != "":
			p.InputRefused = refusal
			req = django.QuoteRequest{}
		default:
			return nil, err
		}
	}
}

// RegionUnreached reports whether the checkout's home delivery names a
// region no carrier delivers to: the region, not the carrier, is what
// changes. A carrier that delivers there but does not take this cart
// (its weight, its parcels) reaches it.
func (p *Pricing) RegionUnreached(s *Session) bool {
	return s.Fulfillment.RegionID != "" && p.ShippingOptions != nil &&
		!slices.ContainsFunc(p.ShippingOptions,
			func(o django.QuoteShippingOption) bool {
				return o.Kind == FulfillmentHomeDelivery
			})
}

// quoted checks that a quote prices every choice it was asked: a row it
// left out would be a total without it.
func quoted(req django.QuoteRequest, q *django.Quote) error {
	switch {
	case req.ShippingKind != "" && (q.Shipping == nil || q.CartDigest == ""),
		req.PayWayID > 0 && q.PaymentMethodFee == nil,
		req.ShippingKind != "" && req.PayWayID > 0 && q.ExpectedTotal == nil:
		return fmt.Errorf("%w: the quote leaves out a chosen row",
			django.ErrUpstreamDown)
	}
	return nil
}

// payWayRefusal reports whether code is one of Django's refusals of a
// pay way for a checkout: not offered for its delivery, or gone.
func payWayRefusal(code string) bool {
	return code == django.CodePayWayUnavailable ||
		code == django.CodePayWayNotFound
}

// shippingRefusal reports whether code is one of Django's refusals of a
// delivery for a cart.
func shippingRefusal(code string) bool {
	switch code {
	case django.CodeShippingUnavailable,
		django.CodeShippingRegionUnavailable,
		django.CodeShippingParcelTooLarge, django.CodeShippingWeightExceeded:
		return true
	}
	return false
}

// addQuote copies the quote's lines and amounts. The total is the quote's
// expected total when it has one (both a delivery and a pay way chosen);
// without, the rows it has, which no order is placed at.
func (p *Pricing) addQuote(q *django.Quote) error {
	if err := p.addLines(q); err != nil {
		return err
	}
	var err error
	if p.ItemsSubtotal, err = money.MinorUnits(q.ItemsSubtotal.String()); err != nil {
		return err
	}
	if p.DiscountTotal, err = money.MinorUnits(q.DiscountTotal.String()); err != nil {
		return err
	}
	if err := p.addDiscounts(q); err != nil {
		return err
	}
	p.Currency = q.Currency
	p.ShippingOptions = q.ShippingOptions
	if q.Shipping != nil {
		if p.DeliveryFee, err = money.MinorUnits(q.Shipping.Price.String()); err != nil {
			return err
		}
		p.HasDelivery = true
	}
	if q.PaymentMethodFee != nil && !q.PaymentMethodFee.Waived {
		if p.PaymentFee, err = money.MinorUnits(
			q.PaymentMethodFee.Amount.String()); err != nil {
			return err
		}
		p.HasPaymentFee = p.PaymentFee > 0
	}
	p.CartDigest = q.CartDigest
	if q.ExpectedTotal != nil {
		p.Total = q.ExpectedTotal.Amount
		return nil
	}
	// As Django adds it up: the discount takes the products to zero at
	// most, and the delivery and the fee come on top.
	p.Total = max(p.ItemsSubtotal-p.DiscountTotal, 0) + p.DeliveryFee +
		p.PaymentFee
	return nil
}

// addLines copies the lines the quote priced, at its prices: a line is
// listed as the quote's total covers it.
func (p *Pricing) addLines(q *django.Quote) error {
	p.Lines = make([]PricedLine, 0, len(q.Lines))
	for _, l := range q.Lines {
		unit, err := money.MinorUnits(l.UnitPrice.String())
		if err != nil {
			return err
		}
		lineTotal, err := money.MinorUnits(l.TotalPrice.String())
		if err != nil {
			return err
		}
		p.Lines = append(p.Lines, PricedLine{
			LineID:     l.ID,
			ProductID:  l.ProductID,
			Title:      l.ProductName,
			ImagePath:  l.MainImagePath,
			Quantity:   l.Quantity,
			UnitMinor:  unit,
			TotalMinor: lineTotal,
		})
	}
	return nil
}

// orderPricing reads the totals of a placed order. Its discounts arrive as
// one sum, not per offer. A gift card is not one of them: it is a way to pay,
// so Django's grand total leaves it out, and counting it here would leave
// the rows short of that total.
func orderPricing(
	ctx context.Context, dj *django.Client, t *tenant.Tenant, orderUUID string,
) (*Pricing, error) {
	o, err := dj.PlacedOrder(ctx, t.Domain, t.DefaultLocale, orderUUID)
	if err != nil {
		return nil, err
	}
	p := &Pricing{
		Lines: make([]PricedLine, 0, len(o.Items)), HasDelivery: true,
		Order: o,
	}
	for _, it := range o.Items {
		unit, err := money.MinorUnits(it.Price.String())
		if err != nil {
			return nil, err
		}
		lineTotal, err := money.MinorUnits(it.TotalPrice.String())
		if err != nil {
			return nil, err
		}
		p.Lines = append(p.Lines, PricedLine{
			LineID:     it.Product.ID,
			ProductID:  it.Product.ID,
			Title:      it.ProductName,
			ImagePath:  it.Product.MainImagePath,
			Quantity:   it.Quantity,
			UnitMinor:  unit,
			TotalMinor: lineTotal,
		})
	}
	b := o.PricingBreakdown
	for _, field := range []struct {
		into *int64
		from string
	}{
		{&p.ItemsSubtotal, b.ItemsSubtotal.String()},
		{&p.DeliveryFee, b.ShippingCost.String()},
		{&p.PaymentFee, b.PaymentMethodFee.String()},
		{&p.Total, b.GrandTotal.String()},
	} {
		if *field.into, err = money.MinorUnits(field.from); err != nil {
			return nil, err
		}
	}
	for _, reduction := range []string{
		b.Discount.String(), b.LoyaltyDiscount.String(),
	} {
		amount, err := money.MinorUnits(reduction)
		if err != nil {
			return nil, err
		}
		p.DiscountTotal += amount
	}
	p.HasPaymentFee = p.PaymentFee > 0
	p.Currency = b.Currency
	return p, nil
}

// addDiscounts copies the quote's per-offer breakdown and its verdict on
// each attached coupon. A coupon that applies with no money of its own
// (free shipping, a gift) takes nothing off, so no offer lists it: it is
// listed at 0. The coupon the quote says order creation refuses is a
// rejection, and so is one it refuses without blocking the order.
func (p *Pricing) addDiscounts(q *django.Quote) error {
	monetary := map[string]bool{}
	for _, ap := range q.AppliedPromotions {
		amount, err := money.MinorUnits(ap.Amount.String())
		if err != nil {
			return err
		}
		p.Discounts = append(p.Discounts, PricedDiscount{
			PromotionID: ap.PromotionID,
			Name:        ap.Name,
			Code:        ap.Code,
			Amount:      amount,
		})
		if ap.Code != "" {
			monetary[ap.Code] = true
		}
	}
	if b := q.BlockingCoupon; b != nil {
		reason := mapDiscountReason(b.Reason)
		p.RefusedCoupons = append(p.RefusedCoupons, DiscountRejection{
			Code: b.Code, Reason: reason,
		})
		p.CouponRefused = &Refusal{Code: reason, Detail: fmt.Sprintf(
			"The store refuses discount code %q (%s) for an order.",
			b.Code, reason)}
	}
	for _, c := range q.AppliedCoupons {
		switch {
		case q.BlockingCoupon != nil && q.BlockingCoupon.Code == c.Code:
		// Refused without blocking the order (another offer won, it
		// applies to nothing in the cart): the quote says why.
		case c.Rejection != "":
			p.RefusedCoupons = append(p.RefusedCoupons, DiscountRejection{
				Code:   c.Code,
				Reason: mapDiscountReason(c.Rejection),
			})
		case !monetary[c.Code]:
			p.Discounts = append(p.Discounts, PricedDiscount{
				Name: c.Code,
				Code: c.Code,
			})
		}
	}
	return nil
}
