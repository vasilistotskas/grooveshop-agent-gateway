package mcpsrv

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// Canonical request shapes for the UCP MCP transport binding. The binding
// separates resource identity from payload: `meta` carries protocol
// metadata, `id` names the target resource, and `checkout` carries the
// domain object. Field names are the wire names from the OpenRPC document
// the profile advertises — hyphenated `ucp-agent` and snake_case payload
// members included — so a platform generating calls from that document
// reaches these tools unmodified.

// UCPAgentIn identifies the calling platform. Maps to the UCP-Agent HTTP
// header on the REST binding.
type UCPAgentIn struct {
	Profile string `json:"profile"`
}

// MetaIn is the request metadata every canonical tool carries.
type MetaIn struct {
	UCPAgent *UCPAgentIn `json:"ucp-agent"`
	// IdempotencyKey is required on complete_checkout and
	// cancel_checkout, where a retried call must not place or cancel a
	// second order.
	IdempotencyKey string `json:"idempotency-key,omitempty"`
}

// errIdempotencyKeyForm refuses a key outside checkout.ValidIdempotencyKey.
// The call did nothing, so a key of the right form may be sent.
var errIdempotencyKeyForm = invalidInput(
	"meta.idempotency-key must be 1 to %d visible ASCII characters "+
		"(no spaces), such as a UUID; this call did nothing, so send it "+
		"again with a key of that form", checkout.MaxIdempotencyKeyLen)

// validate enforces the binding's metadata rules. needIdempotency is set
// for the two operations the spec singles out for retry safety; their key
// is checked here, before anything is read or written. The profile URL
// itself is vetted when it is resolved (negotiate), where the
// fetch-safety rules live.
func (m *MetaIn) validate(needIdempotency bool) error {
	if m == nil || m.UCPAgent == nil || m.UCPAgent.Profile == "" {
		return invalidInput(
			"meta.ucp-agent.profile is required: it identifies the " +
				"calling platform so capabilities can be negotiated")
	}
	if !needIdempotency {
		return nil
	}
	if m.IdempotencyKey == "" {
		return invalidInput(
			"meta.idempotency-key is required on this operation so a " +
				"retry cannot place or cancel a second order")
	}
	if !checkout.ValidIdempotencyKey(m.IdempotencyKey) {
		return errIdempotencyKeyForm
	}
	return nil
}

// UCPItemIn identifies a product. Only `id` travels on a request — the
// business owns title, pricing and imagery, so the item schema omits
// them in the request direction.
type UCPItemIn struct {
	ID string `json:"id"`
	// QuantityUnit is the sale basis a platform asserts for the line's
	// quantity. Omitted, it asserts nothing. The store sells every item
	// per item (ucp.UnitEach), and the spec forbids reinterpreting
	// another basis, so lines() refuses one.
	QuantityUnit *UCPQuantityUnitIn `json:"quantity_unit"`
}

// UCPQuantityUnitIn is the part of a quantity_unit that is its identity:
// its unit (the schema pins a C62 descriptor's scale to 0).
type UCPQuantityUnitIn struct {
	Unit string `json:"unit"`
}

// UCPLineItemReqIn is one requested line. The business assigns line ids,
// and a line's product names it, so a line's `id` is not read.
type UCPLineItemReqIn struct {
	Item     UCPItemIn `json:"item"`
	Quantity int       `json:"quantity"`
}

// UCPBuyerReqIn carries the buyer's contact details.
type UCPBuyerReqIn struct {
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	Email       string `json:"email"`
	PhoneNumber string `json:"phone_number"`
}

// UCPInstrumentIn is a submitted payment instrument. Its `type` must be
// one the authoritative response advertised for this checkout, and
// `handler_id` must match the handler that advertised it. No credential
// member is read: the only instrument this business accepts forbids one.
type UCPInstrumentIn struct {
	HandlerID string `json:"handler_id"`
	Type      string `json:"type"`
	Selected  bool   `json:"selected"`
}

// UCPPaymentIn is the payment object, required when completing.
type UCPPaymentIn struct {
	Instruments []UCPInstrumentIn `json:"instruments"`
}

// UCPDiscountsIn is the discount extension's member: the codes to apply,
// replacing those submitted before. The store applies one code per
// order; extra codes come back rejected in `messages`.
type UCPDiscountsIn struct {
	Codes []string `json:"codes"`
}

// UCPFulfillmentIn is the fulfillment extension's member: the methods
// the platform chose.
type UCPFulfillmentIn struct {
	Methods []UCPFulfillmentMethodIn `json:"methods"`
}

// UCPFulfillmentMethodIn is one method of a request. The business
// fulfils the whole cart one way, so a method's `line_item_ids` only say
// which method is chosen. An update may name the method by the `id` the
// business gave it instead of its `type` (the spec's update requires
// only the lines): methodType reads either.
type UCPFulfillmentMethodIn struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	LineItemIDs []string `json:"line_item_ids"`
	// Destinations is the shipping address the platform writes, under a
	// shipping method.
	Destinations          []UCPShippingDestinationIn `json:"destinations"`
	SelectedDestinationID *string                    `json:"selected_destination_id"`
	Groups                []UCPFulfillmentGroupIn    `json:"groups"`
}

// UCPShippingDestinationIn is a shipping address a platform writes. Its
// contact members (first_name, last_name, phone_number) are not read: the
// order's contact is the checkout's buyer.
type UCPShippingDestinationIn struct {
	ID              string `json:"id"`
	StreetAddress   string `json:"street_address"`
	ExtendedAddress string `json:"extended_address"`
	AddressLocality string `json:"address_locality"`
	AddressRegion   string `json:"address_region"`
	AddressCountry  string `json:"address_country"`
	PostalCode      string `json:"postal_code"`
}

// UCPFulfillmentGroupIn is the group a platform selects an option of.
type UCPFulfillmentGroupIn struct {
	SelectedOptionID *string `json:"selected_option_id"`
}

// UCPContextIn is the part of a checkout's context (common/types/
// context.json) the business reads: where the buyer is, near which the
// pickup points are listed.
type UCPContextIn struct {
	AddressCountry string `json:"address_country"`
	PostalCode     string `json:"postal_code"`
}

// UCPCheckoutIn is the `checkout` of a create or an update, decoded from
// what the spec's request schema accepts (ucp_inputs.go). Extensions
// compose FLAT onto the checkout object rather than nesting under their
// capability names: `discounts` is the discount extension's and
// `fulfillment` the fulfillment extension's, each read only while its
// extension is negotiated.
type UCPCheckoutIn struct {
	LineItems   []UCPLineItemReqIn `json:"line_items"`
	Buyer       *UCPBuyerReqIn     `json:"buyer"`
	Context     *UCPContextIn      `json:"context"`
	Fulfillment *UCPFulfillmentIn  `json:"fulfillment"`
	Discounts   *UCPDiscountsIn    `json:"discounts"`
	UCPPaymentChoice
}

// UCPPaymentChoice is how a request selects its payment method, and all a
// complete_checkout reads of its `checkout`: the spec omits every other
// member from the complete request.
type UCPPaymentChoice struct {
	Payment *UCPPaymentIn `json:"payment"`
	// PayWayID selects a payment method UCP cannot currently name.
	//
	// `payment.instruments` can only carry a type the checkout
	// advertised, and this business advertises only what an agent can
	// settle itself — cash on delivery. An ONLINE method has no
	// instrument type, because settling it means sending the buyer to
	// the PSP's own page, which UCP models as an escalation rather than
	// as an instrument. Until that option is modelled as an instrument
	// in its own right, an agent choosing card payment has no canonical
	// way to say so, and this member is how it does.
	//
	// It is the member of the business's declared extension
	// space.grooveshop.payments.hosted_selection, described in the
	// published schema beside the spec's members. Unlike other members
	// of an extension that was not negotiated, it is refused rather than
	// ignored (applyHostedSelection).
	PayWayID int64 `json:"pay_way_id"`
}

// buyer converts the request buyer into the session shape, without the white
// space around each text: none when the request carries none.
func (c *UCPCheckoutIn) buyer() checkout.Buyer {
	if c == nil || c.Buyer == nil {
		return checkout.Buyer{}
	}
	return checkout.Buyer{
		FirstName: strings.TrimSpace(c.Buyer.FirstName),
		LastName:  strings.TrimSpace(c.Buyer.LastName),
		Email:     strings.TrimSpace(c.Buyer.Email),
		Phone:     strings.TrimSpace(c.Buyer.PhoneNumber),
	}
}

// submittedDelivery is a delivery as a request makes it.
type submittedDelivery struct {
	// to holds no region: the order's is the store's code for the one
	// named.
	to checkout.Fulfillment
	// region names the address's region, by its code or its name.
	region string
}

// delivery is the checkout's delivery as the request makes it, nil while
// the fulfillment extension is not negotiated: its member is then
// ignored, and the stored delivery kept. The request replaces the
// delivery: without a chosen method, it has none.
//
// A cart goes one way: the chosen method is the request's only one, or
// the one of its two whose line_item_ids name the lines.
//   - shipping: its destination is the address, and its group's
//     selected_option_id the carrier. A destination the request does not
//     write, named by the id this business gave it, is held's address.
//   - pickup: its selected_destination_id is a pickup point this business
//     names (ucp.ParsePickupLocation), listed by this checkout or not;
//     the point's network is the carrier.
//
// A request asking for more is refused: another method type, two of one
// type, both naming the lines, a second destination or group, a
// destination id this business never gave.
func (c *UCPCheckoutIn) delivery(
	neg ucp.Negotiated, held checkout.Fulfillment,
) (*submittedDelivery, error) {
	if !neg.Has(ucp.CapabilityFulfillment) {
		return nil, nil
	}
	var out submittedDelivery
	if c == nil || c.Fulfillment == nil {
		return &out, nil
	}
	byType := map[string]int{}
	types := make([]string, len(c.Fulfillment.Methods))
	for i, m := range c.Fulfillment.Methods {
		typ, err := methodType(i, m)
		if err != nil {
			return nil, err
		}
		types[i] = typ
		switch _, twice := byType[typ]; {
		case typ != ucp.FulfillmentMethodType &&
			typ != ucp.PickupMethodType:
			return nil, invalidInput("checkout.fulfillment.methods[%d]."+
				"type %s is not offered: this store delivers by %q or %q",
				i, quoted(typ), ucp.FulfillmentMethodType, ucp.PickupMethodType)
		case twice:
			return nil, invalidInput("checkout.fulfillment.methods[%d]: "+
				"this store delivers a cart one way, by one %q method",
				i, typ)
		}
		byType[typ] = i
	}
	chosen := -1
	switch len(byType) {
	case 0:
		return &out, nil
	case 1:
		for _, i := range byType {
			chosen = i
		}
	default:
		for _, i := range byType {
			if len(c.Fulfillment.Methods[i].LineItemIDs) == 0 {
				continue
			}
			if chosen >= 0 {
				return nil, invalidInput("checkout.fulfillment.methods: " +
					"a cart goes one way, so only the chosen method's " +
					"line_item_ids name its lines")
			}
			chosen = i
		}
		if chosen < 0 {
			return &out, nil
		}
	}
	m := c.Fulfillment.Methods[chosen]
	at := fmt.Sprintf("checkout.fulfillment.methods[%d]", chosen)
	if types[chosen] == ucp.PickupMethodType {
		to, err := pickupDelivery(m, at, held)
		if err != nil {
			return nil, err
		}
		return &submittedDelivery{to: to}, nil
	}
	f := &out.to
	selected := ""
	if m.SelectedDestinationID != nil {
		selected = *m.SelectedDestinationID
	}
	switch d := m.Destinations; {
	case len(d) > 1:
		return nil, invalidInput("%s.destinations: this store delivers "+
			"a cart to one address", at)
	case len(d) == 1:
		// A destination written without an id has the one this business
		// gives it.
		id := d[0].ID
		if id == "" {
			id = ucp.DestinationID
		}
		if selected != "" && selected != id {
			return nil, invalidInput("%s.selected_destination_id %s is "+
				"not the destination written (%s)", at, quoted(selected),
				quoted(id))
		}
		f.Street = d[0].StreetAddress
		f.AddressLine2 = d[0].ExtendedAddress
		f.City = d[0].AddressLocality
		f.Zipcode = d[0].PostalCode
		f.CountryCode = d[0].AddressCountry
		out.region = d[0].AddressRegion
	case selected == ucp.DestinationID && !held.Pickup() &&
		held.HasAddress():
		*f = held
		f.Kind, f.ProviderCode, f.RegionID = "", "", ""
		out.region = held.RegionID
	case selected != "":
		return nil, invalidInput("%s.selected_destination_id %s names no "+
			"destination of this checkout: write the address in %s."+
			"destinations", at, quoted(selected), at)
	}
	switch g := m.Groups; {
	case len(g) > 1:
		return nil, invalidInput("%s.groups: this store ships a cart in "+
			"one group", at)
	case len(g) == 1 && g[0].SelectedOptionID != nil &&
		*g[0].SelectedOptionID != "":
		f.Kind = checkout.FulfillmentHomeDelivery
		f.ProviderCode = *g[0].SelectedOptionID
	}
	return &out, nil
}

// pickupDelivery is the delivery a chosen pickup method makes: to the
// point its selected_destination_id names, none yet without one. The
// catalogue's word on a point the checkout already holds is kept.
func pickupDelivery(
	m UCPFulfillmentMethodIn, at string, held checkout.Fulfillment,
) (checkout.Fulfillment, error) {
	f := checkout.Fulfillment{Kind: checkout.FulfillmentPickupPoint}
	if m.SelectedDestinationID == nil || *m.SelectedDestinationID == "" {
		return f, nil
	}
	l, err := ucp.ParsePickupLocation(*m.SelectedDestinationID)
	if err != nil {
		return f, invalidInput("%s.selected_destination_id %s is not a "+
			"pickup point of this store: select one of the pickup "+
			"method's destinations, or a destinationId from "+
			"find_pickup_points", at, quoted(*m.SelectedDestinationID))
	}
	f.ProviderCode, f.CountryCode = l.Provider, strings.ToUpper(l.Country)
	switch l.Provider {
	case django.ShippingProviderACS:
		f.AcsStationExternalID, f.AcsStationBranch = l.ID, l.Branch
	case django.ShippingProviderBoxNow:
		f.BoxnowLockerID = l.ID
	}
	if held.Pickup() && held.PickupPoint() == f.PickupPoint() &&
		held.ProviderCode == f.ProviderCode {
		f.Point = held.Point
	}
	return f, nil
}

// methodType is the type of the request's method i: its type, or the
// type of the business's method its id names. An id the business never
// gave, a type its id contradicts, and neither are refused.
func methodType(i int, m UCPFulfillmentMethodIn) (string, error) {
	byID := map[string]string{
		ucp.FulfillmentMethodID: ucp.FulfillmentMethodType,
		ucp.PickupMethodID:      ucp.PickupMethodType,
	}
	switch named, known := byID[m.ID]; {
	case m.ID == "" && m.Type == "":
		return "", invalidInput("checkout.fulfillment.methods[%d]: name "+
			"the method by its type or its id", i)
	case m.ID == "":
		return m.Type, nil
	case !known:
		return "", invalidInput("checkout.fulfillment.methods[%d].id %s "+
			"names no method of this checkout: its methods are %q and %q",
			i, quoted(m.ID), ucp.FulfillmentMethodID, ucp.PickupMethodID)
	case m.Type != "" && m.Type != named:
		return "", invalidInput("checkout.fulfillment.methods[%d]: id %q "+
			"is the %q method, not %s", i, m.ID, named, quoted(m.Type))
	default:
		return named, nil
	}
}

// lines flattens the requested line items into product lines. Item ids
// are strings on the wire and integers in the catalog.
func (c *UCPCheckoutIn) lines() ([]checkout.Line, error) {
	if c == nil {
		return nil, nil
	}
	out := make([]checkout.Line, 0, len(c.LineItems))
	for i, li := range c.LineItems {
		id, ok := checkout.ProductID(li.Item.ID)
		if !ok {
			return nil, invalidInput(
				"checkout.line_items[%d].item.id %s is not a product id",
				i, quoted(li.Item.ID))
		}
		if u := li.Item.QuantityUnit; u != nil && u.Unit != ucp.UnitEach {
			return nil, invalidInput(
				"checkout.line_items[%d].item.quantity_unit %s is not this "+
					"item's sale basis: the store sells it per item (%s). "+
					"Send the quantity as a count of items, and omit "+
					"quantity_unit or send %s", i, quoted(u.Unit),
				ucp.UnitEach, ucp.UnitEach)
		}
		out = append(out,
			checkout.Line{ProductID: id, Quantity: li.Quantity})
	}
	merged, err := checkout.MergeLines(out)
	if errors.Is(err, checkout.ErrInvalidQuantity) {
		return nil, invalidInput("checkout.line_items: %v", err)
	}
	return merged, err
}

// resolvePayWay maps a submitted instrument onto the merchant pay-way
// that settles it. The instrument type is the protocol's vocabulary; the
// pay-way id is the store's, and only the business can bridge them.
//
// A type the store cannot settle is rejected rather than silently
// ignored: completing against an unhonourable instrument would place an
// order the buyer never authorised a way to pay for.
//
// The candidates are the methods offered for the session's delivery, so
// an instrument the chosen carrier cannot settle is refused here rather
// than by Django at order creation. held is the method the checkout
// holds, kept when it settles the instrument (instrumentPayWay).
func resolvePayWay(
	ctx context.Context, dj *django.Client, t *tenant.Tenant,
	f checkout.Fulfillment, held int64, instruments []UCPInstrumentIn,
) (int64, error) {
	// Honour the platform's selection when it marks one, else the first.
	chosen := instruments[0]
	for _, in := range instruments {
		if in.Selected {
			chosen = in
			break
		}
	}
	if chosen.HandlerID != "" && chosen.HandlerID != ucp.HandlerID {
		return 0, invalidInput(
			"unknown payment handler_id %s; this store advertises %q",
			quoted(chosen.HandlerID), ucp.HandlerID)
	}

	pws, err := checkout.PayWaysFor(ctx, dj, t, f)
	if err != nil {
		return 0, upstreamErr(err, "payment methods are unavailable")
	}
	if id := instrumentPayWay(pws, chosen.Type, held); id > 0 {
		return id, nil
	}
	return 0, &mcptool.ToolError{Code: mcptool.CodeUnsupported,
		Hint: fmt.Sprintf("payment instrument type %s is not available "+
			"for this checkout", quoted(chosen.Type))}
}

// instrumentPayWay is the method among pws that settles an instrument
// type: held when it is one of them, else the first; 0 when none does.
// A store may have several of one type, each offered for other carriers,
// so naming the instrument the checkout holds again keeps its method,
// and a complete that names it is not a change of method.
func instrumentPayWay(pws []django.PayWay, kind string, held int64) int64 {
	var first int64
	for i := range pws {
		pw := &pws[i]
		// Positive test, not "not online". An ONLINE pay way is not an
		// agent-payable instrument (it needs the store's hosted flow),
		// and neither is one whose settlement we cannot read — the
		// profile fails CLOSED by design, so an absent field must
		// withhold the instrument rather than advertise it.
		if !pw.Active || !pw.IsCollectedLater() || pw.ProviderCode == "" {
			continue
		}
		if k, ok := ucp.InstrumentTypeFor(pw.ProviderCode); !ok || k != kind {
			continue
		}
		if pw.ID == held {
			return held
		}
		if first == 0 {
			first = pw.ID
		}
	}
	return first
}

// discountCodes reports the submitted codes, and whether the request
// names any: `discounts.codes`, read only while the discount extension
// is negotiated. An empty array names none, and clears them.
func (c *UCPCheckoutIn) discountCodes(neg ucp.Negotiated) ([]string, bool) {
	if c == nil || c.Discounts == nil || c.Discounts.Codes == nil ||
		!neg.Has(ucp.CapabilityDiscount) {
		return nil, false
	}
	return c.Discounts.Codes, true
}

// replacedDiscountCodes is discountCodes for an update, which replaces the
// checkout: with the extension negotiated, a request without codes holds
// none, and the cart's coupon is cleared. A checkout's codes are its
// cart's, a coupon the cart held before the checkout included
// (ucp.renderDiscounts lists it), so the clear does not depend on what
// this checkout submitted; the store's removal changes nothing on a cart
// without one.
func (c *UCPCheckoutIn) replacedDiscountCodes(
	neg ucp.Negotiated,
) ([]string, bool) {
	codes, ok := c.discountCodes(neg)
	if !ok && neg.Has(ucp.CapabilityDiscount) {
		return []string{}, true
	}
	return codes, ok
}

// applyTo copies the submitted buyer and delivery onto the session, and
// returns the delivery when it set one: its region is applyRegion's to
// settle. An update replaces the checkout, so each is what the request
// carries, none included; the delivery only while the fulfillment extension
// is negotiated (delivery).
//
// A text longer than the store takes is refused, before anything is looked up
// or stored for the request.
//
// Payment is deliberately NOT applied here: resolving an instrument to a
// pay-way needs the merchant's catalogue, so it happens where a client
// is available.
func (c *UCPCheckoutIn) applyTo(
	s *checkout.Session, neg ucp.Negotiated,
) (*submittedDelivery, error) {
	// Decoded first, so a refused request applies nothing.
	delivered, err := c.delivery(neg, s.Fulfillment)
	if err != nil {
		return nil, err
	}
	codes, _ := c.discountCodes(neg)
	if err := checkout.CheckDiscountCodes(codes); err != nil {
		return nil, overlongInput(err)
	}
	s.Buyer = c.buyer()
	// The context is not in the response: one the request omits keeps
	// the locality the checkout holds. It is a hint the business may
	// ignore (the spec's "provisional, non-binding"): a country that is
	// not two letters is ignored, never sent to the store as the buyer's,
	// and so is a postal code longer than any.
	if c != nil && c.Context != nil {
		country := strings.TrimSpace(c.Context.AddressCountry)
		if !checkout.IsCountryCode(country) {
			country = ""
		}
		postalCode := strings.TrimSpace(c.Context.PostalCode)
		if django.CheckLengths(
			django.OrderCreate{Zipcode: postalCode}) != nil {
			postalCode = ""
		}
		s.Locality = checkout.Locality{
			CountryCode: strings.ToUpper(country),
			PostalCode:  postalCode,
		}
	}
	if delivered != nil {
		s.Deliver(delivered.to)
	}
	return delivered, overlongInput(s.CheckLengths())
}

// submittedAs names, in a request, what the store's order body calls by the
// key. The order's region is none of a request's texts (submittedDelivery).
var submittedAs = map[string]string{
	"firstName":            "checkout.buyer.first_name",
	"lastName":             "checkout.buyer.last_name",
	"email":                "checkout.buyer.email",
	"phone":                "checkout.buyer.phone_number",
	"street":               "the destination's street_address",
	"addressLine2":         "the destination's extended_address",
	"city":                 "the destination's address_locality",
	"zipcode":              "the destination's postal_code",
	"countryId":            "the destination's address_country",
	"shippingProviderCode": "the group's selected_option_id",
	"acsStationExternalId": "the method's selected_destination_id",
	"acsStationBranch":     "the method's selected_destination_id",
	"boxnowLockerId":       "the method's selected_destination_id",
	"codes":                "checkout.discounts.codes",
}

// overlongInput refuses a request for its texts that are longer than the
// store takes (a *django.OverlongError), named as the request does; nil for
// nil.
func overlongInput(err error) error {
	e, ok := errors.AsType[*django.OverlongError](err)
	if !ok {
		return err
	}
	texts := make([]string, 0, len(e.Parts))
	for _, o := range e.Parts {
		texts = append(texts, o.Text(submittedAs[o.Field]))
	}
	return invalidInput("%s", strings.Join(texts, " "))
}

// namesPayment reports whether the request selects a payment method: an
// instrument, or a hosted pay_way_id. `payment: {}` selects none.
func (c *UCPPaymentChoice) namesPayment() bool {
	return c.PayWayID > 0 ||
		c.Payment != nil && len(c.Payment.Instruments) > 0
}

// applyHostedSelection honours a submitted pay-way id, refusing it unless
// the hosted-selection extension is negotiated for this request — which
// needs the tenant's gate on (the business declares it only then) and
// the platform declaring it too.
//
// Refusing beats ignoring: a platform that named a method and got a
// silent no-op would complete against whatever was selected before, and
// the buyer could be charged a different way than the agent chose.
func (c *UCPPaymentChoice) applyHostedSelection(
	s *checkout.Session, neg ucp.Negotiated,
) error {
	if c == nil || c.PayWayID <= 0 {
		return nil
	}
	if c.Payment != nil && len(c.Payment.Instruments) > 0 {
		return invalidInput(
			"send either checkout.pay_way_id or checkout.payment." +
				"instruments, not both: they select competing payment " +
				"methods")
	}
	if !neg.Has(ucp.HostedSelectionCapability) {
		return invalidInput(
			"checkout.pay_way_id is not accepted: the %s capability is "+
				"not negotiated (this store may not offer it, or your "+
				"profile does not declare it). Submit one of the "+
				"instruments the checkout advertises, or hand the buyer "+
				"to continue_url", ucp.HostedSelectionCapability)
	}
	s.PayWayID = c.PayWayID
	return nil
}
