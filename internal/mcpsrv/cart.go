package mcpsrv

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// CartItemOut is one cart line in tool output.
type CartItemOut struct {
	ItemID     int64  `json:"itemId" jsonschema:"line id for update_cart_item/remove_cart_item"`
	ProductID  int64  `json:"productId"`
	Name       string `json:"name"`
	Quantity   int    `json:"quantity"`
	UnitPrice  string `json:"unitPrice" jsonschema:"VAT-inclusive"`
	TotalPrice string `json:"totalPrice"`
	// One field as on a product; a cart line has no price before a sale.
	PricePerUnit string `json:"pricePerUnit,omitempty" jsonschema:"unitPrice per kilogram, litre or other unit; say it whenever you say the price"`
}

type CartOut struct {
	CartID     string        `json:"cartId" jsonschema:"persist this and pass it to every cart and checkout tool"`
	Items      []CartItemOut `json:"items"`
	TotalItems int           `json:"totalItems"`
	Total      string        `json:"total" jsonschema:"VAT-inclusive items total, before promotionDiscount"`
	Currency   string        `json:"currency"`
	// Discount fields are present only when non-zero.
	PromotionDiscount  string             `json:"promotionDiscount,omitempty" jsonschema:"promotion/coupon discount subtracted from total at checkout"`
	TotalDiscountValue string             `json:"totalDiscountValue,omitempty" jsonschema:"product markdown savings already included in item prices"`
	AppliedCouponCodes []string           `json:"appliedCouponCodes,omitempty" jsonschema:"coupon codes that currently apply to this cart"`
	RefusedCoupons     []RefusedCouponOut `json:"refusedCoupons,omitempty" jsonschema:"coupon codes attached to the cart that do not apply now, with the store's reason"`
	FreeShipping       bool               `json:"freeShipping,omitempty" jsonschema:"a promotion grants free delivery on this cart"`
	TotalWeightGrams   int                `json:"totalWeightGrams" jsonschema:"cart weight; pass it with cartId to get_shipping_options so options the cart is too heavy or too large for are left out"`
	FreeThresholdValue string             `json:"freeThresholdValue" jsonschema:"what free shipping and a payment method's freeThreshold are judged on: the items after promotionDiscount, excluding shipping and fees; compare thresholds with this, never with total"`
}

// RefusedCouponOut is an attached coupon the store refuses now — its item
// left the cart, a better automatic offer won, its gift ran out.
type RefusedCouponOut struct {
	Code   string `json:"code"`
	Reason string `json:"reason" jsonschema:"the store's discount_code_* reason"`
}

func (h *handlers) cartOut(
	t *tenant.Tenant, lang string, c *django.Cart,
) CartOut {
	out := CartOut{
		CartID:             c.UUID,
		TotalItems:         c.TotalItems,
		Total:              num(c.TotalPrice),
		Currency:           t.DefaultCurrency,
		Items:              make([]CartItemOut, 0, len(c.Items)),
		PromotionDiscount:  posNum(c.PromotionDiscount),
		TotalDiscountValue: posNum(c.TotalDiscountValue),
		FreeShipping:       c.PromotionFreeShipping,
		TotalWeightGrams:   c.TotalWeightGrams,
		FreeThresholdValue: num(c.FreeThresholdValue),
	}
	for _, coupon := range c.AppliedCoupons {
		if coupon.Rejection != "" {
			out.RefusedCoupons = append(out.RefusedCoupons, RefusedCouponOut{
				Code: coupon.Code, Reason: coupon.Rejection,
			})
			continue
		}
		out.AppliedCouponCodes = append(out.AppliedCouponCodes, coupon.Code)
	}
	for _, it := range c.Items {
		tr := django.Localized(it.Product.Translations, lang)
		out.Items = append(out.Items, CartItemOut{
			ItemID:     it.ID,
			ProductID:  it.Product.ID,
			Name:       tr.Name,
			Quantity:   it.Quantity,
			UnitPrice:  num(it.FinalPrice),
			TotalPrice: num(it.TotalPrice),
			PricePerUnit: pricePerUnitOf(
				it.PricePerUnit, t.DefaultCurrency),
		})
	}
	return out
}

func (h *handlers) cartSummary(out CartOut) *mcp.CallToolResult {
	var note strings.Builder
	if out.PromotionDiscount != "" {
		fmt.Fprintf(&note, " A promotion discount of %s %s",
			out.PromotionDiscount, out.Currency)
		if len(out.AppliedCouponCodes) > 0 {
			fmt.Fprintf(&note, " (coupon %s)",
				strings.Join(out.AppliedCouponCodes, ", "))
		}
		note.WriteString(" applies at checkout.")
	}
	if out.FreeShipping {
		note.WriteString(" Shipping is free on this cart.")
	}
	for _, refused := range out.RefusedCoupons {
		fmt.Fprintf(&note, " Coupon %s is attached but does not apply (%s).",
			refused.Code, refused.Reason)
	}
	return textResult(
		"Cart %s holds %d items totalling %s %s (VAT included).%s Persist "+
			"cartId for later calls; hand the shopper get_checkout_link "+
			"when they're ready to pay.",
		out.CartID, out.TotalItems, out.Total, out.Currency, note.String(),
	)
}

type CreateCartOut struct {
	CartID string `json:"cartId" jsonschema:"persist this and pass it to every cart and checkout tool"`
}

func (h *handlers) createCart(
	ctx context.Context, _ *mcp.CallToolRequest, _ struct{},
) (*mcp.CallToolResult, CreateCartOut, error) {
	var out CreateCartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	c, err := h.deps.Django.GetCart(ctx, t.Domain, lang, "")
	if err != nil {
		return nil, out, upstreamErr(err, "the cart service is unavailable")
	}
	out.CartID = c.UUID
	return textResult(
		"Created cart %s. Persist this cartId — it identifies the "+
			"shopper's cart in every subsequent call.", out.CartID,
	), out, nil
}

type GetCartIn struct {
	CartID string `json:"cartId" jsonschema:"the cartId a cart tool returned"`
}

// hasCart reports whether the call names a cart: its cartId, or a
// signed-in shopper's own cart, which the cart token reaches.
func hasCart(ctx context.Context, cartID string) bool {
	return cartID != "" || django.HasCartToken(ctx)
}

// noCart answers a tool that acts on a cart when the call names none: no
// cartId and no signed-in shopper. That is a shopper with no cart yet, or
// a caller that left out the id it holds, which the tool cannot tell
// apart; the hint covers both, then says what to do when there is none.
func noCart(hint string) *mcptool.ToolError {
	return &mcptool.ToolError{Code: mcptool.CodeNoCart,
		Detail: "no cartId was given and the shopper is not signed in",
		Hint:   "pass the cartId you were given, if any; " + hint}
}

func (h *handlers) getCart(
	ctx context.Context, _ *mcp.CallToolRequest, in GetCartIn,
) (*mcp.CallToolResult, CartOut, error) {
	var out CartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if !hasCart(ctx, in.CartID) {
		return nil, out, noCart("if there is none, nothing has been " +
			"added yet: the cart is empty, and add_to_cart creates it")
	}
	c, err := h.deps.Django.GetCart(ctx, t.Domain, lang, in.CartID)
	if err != nil {
		return nil, out, h.cartGoneErr(err)
	}
	out = h.cartOut(t, lang, c)
	return h.cartSummary(out), out, nil
}

type AddToCartIn struct {
	CartID    string `json:"cartId,omitempty" jsonschema:"omit on the first add to create a cart implicitly"`
	ProductID int64  `json:"productId"`
	Quantity  *int   `json:"quantity,omitempty" jsonschema:"default 1, max 999"`
}

func (h *handlers) addToCart(
	ctx context.Context, _ *mcp.CallToolRequest, in AddToCartIn,
) (*mcp.CallToolResult, CartOut, error) {
	var out CartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if in.ProductID <= 0 {
		return nil, out, errors.New("productId is required")
	}
	// Only an omitted quantity defaults. Django refuses one below 1 in the
	// store's words: read as 1, an agent reducing a cart would add to it.
	qty := 1
	if in.Quantity != nil {
		qty = *in.Quantity
	}

	// A signed-in shopper's cart is reached through their cart token,
	// whatever id is named: there is no guest cart to create first.
	cartID := in.CartID
	if cartID == "" && !django.HasCartToken(ctx) {
		c, err := h.deps.Django.GetCart(ctx, t.Domain, lang, "")
		if err != nil {
			return nil, out, upstreamErr(err,
				"the cart service is unavailable")
		}
		cartID = c.UUID
	}

	addCtx, added := idempotent(ctx, fmt.Sprintf(
		"add_to_cart:%s:%d:%d", cartID, in.ProductID, qty))
	// Finished even when the shopper leaves (the client's timeout bounds
	// it), so the store records an outcome their retry is answered with.
	_, err = h.deps.Django.AddCartItem(context.WithoutCancel(addCtx),
		t.Domain, lang, cartID, in.ProductID, qty, h.cartAttribution(ctx),
	)
	if err != nil {
		notFound := fmt.Sprintf("product %d was not found", in.ProductID)
		if errors.Is(err, django.ErrCartUnreachable) {
			notFound = "that cart no longer exists, so the product is " +
				"not in it; create a new one with create_cart"
		}
		return nil, out, h.cartErr(err, notFound)
	}
	added()
	cartChanged(ctx)

	c, err := h.deps.Django.GetCart(ctx, t.Domain, lang, cartID)
	if err != nil {
		return nil, out, errReadBack
	}
	out = h.cartOut(t, lang, c)
	return h.cartSummary(out), out, nil
}

// errReadBack is a cart change the store accepted whose cart could not
// be read back (a refused token, an outage): the change happened, so
// the model must neither deny it nor repeat it.
var errReadBack = errors.New("the change was sent and the store " +
	"accepted it, but the cart could not be re-read; tell the shopper " +
	"to check their cart, and do not repeat the change")

type UpdateCartItemIn struct {
	CartID   string `json:"cartId"`
	ItemID   int64  `json:"itemId" jsonschema:"cart line id from the cart's items"`
	Quantity int    `json:"quantity" jsonschema:"new quantity, 1-999"`
}

func (h *handlers) updateCartItem(
	ctx context.Context, _ *mcp.CallToolRequest, in UpdateCartItemIn,
) (*mcp.CallToolResult, CartOut, error) {
	var out CartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if !hasCart(ctx, in.CartID) {
		return nil, out, noCart("if there is none, the cart is empty " +
			"and has no line to change")
	}
	if in.ItemID <= 0 || in.Quantity <= 0 {
		return nil, out, errors.New(
			"itemId and a positive quantity are required; use " +
				"remove_cart_item to delete a line")
	}
	if _, err := h.deps.Django.UpdateCartItem(
		ctx, t.Domain, lang, in.CartID, in.ItemID, in.Quantity,
	); err != nil {
		return nil, out, h.cartErr(err,
			"that cart line was not found; fetch the cart with get_cart")
	}
	cartChanged(ctx)
	c, err := h.deps.Django.GetCart(ctx, t.Domain, lang, in.CartID)
	if err != nil {
		return nil, out, errReadBack
	}
	out = h.cartOut(t, lang, c)
	return h.cartSummary(out), out, nil
}

type RemoveCartItemIn struct {
	CartID string `json:"cartId"`
	ItemID int64  `json:"itemId"`
}

func (h *handlers) removeCartItem(
	ctx context.Context, _ *mcp.CallToolRequest, in RemoveCartItemIn,
) (*mcp.CallToolResult, CartOut, error) {
	var out CartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if !hasCart(ctx, in.CartID) {
		return nil, out, noCart("if there is none, the cart is empty " +
			"and has nothing to remove")
	}
	if in.ItemID <= 0 {
		return nil, out, errors.New("itemId is required")
	}
	if err := h.deps.Django.RemoveCartItem(
		ctx, t.Domain, lang, in.CartID, in.ItemID,
	); err != nil {
		return nil, out, h.cartErr(err,
			"that cart line was not found; fetch the cart with get_cart")
	}
	cartChanged(ctx)
	c, err := h.deps.Django.GetCart(ctx, t.Domain, lang, in.CartID)
	if err != nil {
		return nil, out, errReadBack
	}
	out = h.cartOut(t, lang, c)
	return h.cartSummary(out), out, nil
}

type CheckoutLinkIn struct {
	CartID string `json:"cartId"`
}

type CheckoutLinkOut struct {
	URL string `json:"url"`
}

func (h *handlers) getCheckoutLink(
	ctx context.Context, _ *mcp.CallToolRequest, in CheckoutLinkIn,
) (*mcp.CallToolResult, CheckoutLinkOut, error) {
	var out CheckoutLinkOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	signedIn := django.HasCartToken(ctx)
	if !hasCart(ctx, in.CartID) {
		return nil, out, noCart("if there is none, there is nothing to " +
			"check out yet: ask the shopper what they want, and add it when " +
			"they say so")
	}
	// Validate the cart exists before handing the shopper a dead link.
	if _, err := h.deps.Django.GetCart(
		ctx, t.Domain, lang, in.CartID,
	); err != nil {
		return nil, out, h.cartGoneErr(err)
	}
	// A signed-in shopper's cart is already their session's: the claim
	// link adopts guest carts only, so they go straight to checkout.
	links := h.linksFor(ctx, t)
	out.URL = links.CartClaim(in.CartID)
	if signedIn {
		out.URL = links.Checkout()
	}
	return textResult(
		"Give the shopper this link to review the cart and pay on the "+
			"store's checkout (address, delivery and payment are chosen "+
			"there): %s", out.URL,
	), out, nil
}

type ApplyCouponIn struct {
	CartID string `json:"cartId,omitempty"`
	Code   string `json:"code" jsonschema:"the coupon code exactly as the shopper gave it"`
}

func (h *handlers) applyCoupon(
	ctx context.Context, _ *mcp.CallToolRequest, in ApplyCouponIn,
) (*mcp.CallToolResult, CartOut, error) {
	var out CartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	code := strings.TrimSpace(in.Code)
	if code == "" {
		return nil, out, errors.New("code is required")
	}
	if !hasCart(ctx, in.CartID) {
		// The model is told not to make a cart only to try the code:
		// that changes a cart the shopper never asked to change.
		return nil, out, noCart("if there is none, a coupon needs a " +
			"cart first: ask the shopper which product they want, add it " +
			"when they say so, then apply the code; never add a product " +
			"only to try a code")
	}
	c, err := h.deps.Django.ApplyCoupon(
		ctx, t.Domain, lang, in.CartID, code)
	if rejected, ok := errors.AsType[*django.CouponRejectedError](err); ok {
		return nil, out, &mcptool.ToolError{Code: rejected.Reason,
			Detail: rejected.Detail, Hint: "the store refused coupon " +
				code + "; explain the detail to the shopper"}
	}
	if err != nil {
		return nil, out, h.cartGoneErr(err)
	}
	cartChanged(ctx)
	out = h.cartOut(t, lang, c)
	return h.cartSummary(out), out, nil
}

type RemoveCouponIn struct {
	CartID string `json:"cartId,omitempty"`
}

func (h *handlers) removeCoupon(
	ctx context.Context, _ *mcp.CallToolRequest, in RemoveCouponIn,
) (*mcp.CallToolResult, CartOut, error) {
	var out CartOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if !hasCart(ctx, in.CartID) {
		return nil, out, noCart("if there is none, the cart is empty " +
			"and holds no coupon")
	}
	c, err := h.deps.Django.RemoveCoupon(
		ctx, t.Domain, lang, in.CartID)
	if err != nil {
		return nil, out, h.cartGoneErr(err)
	}
	cartChanged(ctx)
	out = h.cartOut(t, lang, c)
	return h.cartSummary(out), out, nil
}
