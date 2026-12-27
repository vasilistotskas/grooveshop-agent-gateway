package django

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// cartHeaders names the cart of a call: its X-Cart-Id UUID is the cart's
// identity. An empty id names none.
func cartHeaders(cartID string) map[string]string {
	h := map[string]string{}
	if cartID != "" {
		h["X-Cart-Id"] = cartID
	}
	return h
}

// cartTarget picks how a call on an allowlisted cart route names its
// cart, and the cart id the one that answers must be (servedNamed). A
// signed-in shopper's cart token (WithCartToken) wins over cartID and is
// sent instead of X-Cart-Id. The served cart is then trusted, not
// compared: Django resolves the token to exactly that shopper's cart or
// refuses it with 401, and never serves a guest cart in its place, so
// the cart that answers is the one the shopper sees. Comparing it with
// cartID would refuse their own cart whenever the model names a stale
// guest id. Stock, order and payment calls use cartHeaders and never
// carry the token: Django refuses it there. The one order call that
// takes it is LookupOrder, which opens the token owner's own orders.
func (c *Client) cartTarget(
	ctx context.Context, cartID string,
) (headers map[string]string, named string, err error) {
	tok, ok := cartTokenFrom(ctx)
	if !ok {
		return cartHeaders(cartID), cartID, nil
	}
	// A refused token stays refused for the turn; asking again would
	// only spend another round trip on the same 401.
	if tok.Refused() {
		return nil, "", ErrCartTokenRefused
	}
	h := cartHeaders("")
	h["X-Cart-Token"] = tok.value
	return h, "", nil
}

// cartRefusal maps a 401 on a call carrying a cart token to
// ErrCartTokenRefused and records it on the token. The call carries no
// other credential, so a 401 there can only be the token: Django's
// cart_token_invalid (unknown, expired or revoked).
func cartRefusal(ctx context.Context, err error) error {
	tok, ok := cartTokenFrom(ctx)
	if !ok || !errors.Is(err, ErrUnauthorized) {
		return err
	}
	tok.refused.Store(true)
	return ErrCartTokenRefused
}

// servedNamed checks that Django acted on the cart the call named, not
// on the new guest cart it serves in place of one the caller cannot
// reach. An empty name asks for that new cart.
func servedNamed(named, served string) error {
	if named == "" {
		return nil
	}
	n, nerr := uuid.Parse(named)
	s, serr := uuid.Parse(served)
	if nerr != nil || serr != nil || n != s {
		return ErrCartUnreachable
	}
	return nil
}

// Request bodies are typed so the consumer contract
// (contract/django-consumer.openapi.json) is generated from them.
type cartItemCreate struct {
	Product     int64        `json:"product"`
	Quantity    int          `json:"quantity"`
	Attribution *Attribution `json:"attribution,omitempty"`
}

// CartLine is one line of the list a cart is to hold.
type CartLine struct {
	Product  int64 `json:"product" contract:"format=int64"`
	Quantity int   `json:"quantity"`
}

type cartList struct {
	Items       []CartLine   `json:"items"`
	Attribution *Attribution `json:"attribution,omitempty"`
}

// cartServed is what a call that sets a cart reads of its answer: which
// cart Django set.
type cartServed struct {
	UUID string `json:"uuid"`
}

type cartItemUpdate struct {
	Quantity int `json:"quantity"`
}

type couponApply struct {
	Code string `json:"code" contract:"maxLength=40"`
}

// GetCart fetches the cart identified by cartID; with an empty id Django
// auto-creates a fresh guest cart and returns its UUID. That call is
// sent once: a retry would create another.
func (c *Client) GetCart(
	ctx context.Context, host, lang, cartID string,
) (*Cart, error) {
	headers, named, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return nil, err
	}
	_, byToken := headers["X-Cart-Token"]
	var out Cart
	err = c.get(ctx, request{
		path:     "/cart",
		host:     host,
		language: lang,
		headers:  headers,
		out:      &out,
		once:     cartID == "" && !byToken,
	})
	if err != nil {
		return nil, cartRefusal(ctx, err)
	}
	if err := servedNamed(named, out.UUID); err != nil {
		return nil, err
	}
	return &out, nil
}

// AddCartItem adds a product (or increments its line) on the cart.
// Django records attribution as the cart's source on the add that takes
// it from no lines to some, and ignores it on later adds; nil sends none.
// A product the full cart has no room for is a *CartLineLimitError.
func (c *Client) AddCartItem(
	ctx context.Context, host, lang, cartID string, productID int64, qty int,
	attribution *Attribution,
) (*CartItem, error) {
	headers, named, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return nil, err
	}
	body := cartItemCreate{
		Product: productID, Quantity: qty, Attribution: attribution,
	}
	var out CartItem
	err = c.send(ctx, http.MethodPost, request{
		path:     "/cart/item",
		host:     host,
		language: lang,
		headers:  headers,
		body:     body,
		out:      &out,
	})
	if err != nil {
		return nil, cartLineLimit(cartRefusal(ctx, err))
	}
	if err := servedNamed(named, out.CartID); err != nil {
		return nil, err
	}
	return &out, nil
}

// ReplaceCartLines makes lines the whole list of the cart, or changes
// nothing: a product the cart holds that is not in lines goes, and one in
// both keeps its line and gets the quantity of lines. A refusal is a
// *CartLinesRefusedError naming every refused line, or a
// *CartLineLimitError for a list longer than a cart may be. Django records
// attribution as the cart's source when the list fills an empty cart, and
// ignores it on a cart that holds lines.
//
// ErrNotFound does not say the list was not written: a sign-in or a
// payment can take the cart between the write and its answer.
func (c *Client) ReplaceCartLines(
	ctx context.Context, host, lang, cartID string, lines []CartLine,
	attribution *Attribution,
) error {
	headers, named, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return err
	}
	var out cartServed
	err = c.send(ctx, http.MethodPut, request{
		path:     "/cart/item",
		host:     host,
		language: lang,
		headers:  headers,
		body:     cartList{Items: lines, Attribution: attribution},
		out:      &out,
	})
	if err != nil {
		return cartLinesRefused(
			cartLineLimit(cartRefusal(ctx, err)), lines)
	}
	return servedNamed(named, out.UUID)
}

// cartLineLimit reads Django's cart_line_limit into a *CartLineLimitError,
// and gives any other error back. One without its limit is not the answer
// Django documents, so it is a decode error, as any such body is.
func cartLineLimit(err error) error {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Code != CodeCartLineLimit {
		return err
	}
	var body struct {
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal(apiErr.Body, &body); err != nil {
		return fmt.Errorf("django: decode %s: %w", CodeCartLineLimit, err)
	}
	if body.Limit < 1 {
		return fmt.Errorf("django: decode %s: limit is %d",
			CodeCartLineLimit, body.Limit)
	}
	return &CartLineLimitError{Limit: body.Limit, Detail: apiErr.Detail}
}

// cartLinesRefused reads Django's refusal of lines into a
// *CartLinesRefusedError, and gives any other error back. Django names a
// refused line by its place in the list, under `items`, and says why on
// its product or its quantity ("/items/1/quantity"). A body that names
// anything else is not such a refusal.
func cartLinesRefused(err error, lines []CartLine) error {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || !errors.Is(err, ErrValidation) {
		return err
	}
	type placed struct {
		at   int
		line RefusedLine
	}
	var refused []placed
	for _, f := range apiErr.FieldErrors() {
		rest, _ := strings.CutPrefix(f.Path, "/items/")
		place, _, _ := strings.Cut(rest, "/")
		at, convErr := strconv.Atoi(place)
		if convErr != nil || at < 0 || at >= len(lines) {
			return err
		}
		refused = append(refused, placed{at, RefusedLine{
			CartLine: lines[at], Code: f.Code, Detail: f.Message,
		}})
	}
	if len(refused) == 0 {
		return err
	}
	// The places are the body's keys, whose order is not the list's.
	slices.SortStableFunc(refused, func(a, b placed) int {
		return cmp.Compare(a.at, b.at)
	})
	out := &CartLinesRefusedError{}
	for _, r := range refused {
		out.Lines = append(out.Lines, r.line)
	}
	return out
}

func (c *Client) UpdateCartItem(
	ctx context.Context, host, lang, cartID string, itemID int64, qty int,
) (*CartItem, error) {
	headers, named, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return nil, err
	}
	var out CartItem
	err = c.send(ctx, http.MethodPut, request{
		path:     "/cart/item/{id}",
		rawPath:  fmt.Sprintf("/cart/item/%d", itemID),
		host:     host,
		language: lang,
		headers:  headers,
		body:     cartItemUpdate{Quantity: qty},
		out:      &out,
	})
	if err != nil {
		return nil, cartRefusal(ctx, err)
	}
	if err := servedNamed(named, out.CartID); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) RemoveCartItem(
	ctx context.Context, host, lang, cartID string, itemID int64,
) error {
	headers, _, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return err
	}
	return cartRefusal(ctx, c.send(ctx, http.MethodDelete, request{
		path:     "/cart/item/{id}",
		rawPath:  fmt.Sprintf("/cart/item/%d", itemID),
		host:     host,
		language: lang,
		headers:  headers,
	}))
}

// ApplyCoupon attaches a discount code to the cart (the store keeps one
// coupon per cart — a new code replaces the previous one) and returns the
// updated cart. A refusal surfaces as *CouponRejectedError carrying the
// machine-readable reason. A code no coupon can have (longer than Django
// stores one) is refused by its form, before any coupon is looked up: a
// code that does not exist, like any other.
func (c *Client) ApplyCoupon(
	ctx context.Context, host, lang, cartID, code string,
) (*Cart, error) {
	headers, named, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return nil, err
	}
	var out Cart
	err = c.send(ctx, http.MethodPost, request{
		path:     "/cart/coupon",
		host:     host,
		language: lang,
		headers:  headers,
		body:     couponApply{Code: code},
		out:      &out,
	})
	if err != nil {
		err = cartRefusal(ctx, err)
		if e, ok := errors.AsType[*OverlongError](err); ok {
			return nil, &CouponRejectedError{
				Reason: ReasonCouponInvalid, Detail: e.Error(),
			}
		}
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok || !errors.Is(err, ErrValidation) {
			return nil, err
		}
		if apiErr.Reason != "" {
			return nil, &CouponRejectedError{
				Reason: apiErr.Reason, Detail: apiErr.Detail,
			}
		}
		for _, f := range apiErr.FieldErrors() {
			if f.Path == "/code" {
				return nil, &CouponRejectedError{
					Reason: ReasonCouponInvalid, Detail: f.Message,
				}
			}
		}
		return nil, err
	}
	if err := servedNamed(named, out.UUID); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveCoupon detaches the applied coupon (a no-op cart comes back
// unchanged) and returns the updated cart.
func (c *Client) RemoveCoupon(
	ctx context.Context, host, lang, cartID string,
) (*Cart, error) {
	headers, named, err := c.cartTarget(ctx, cartID)
	if err != nil {
		return nil, err
	}
	var out Cart
	err = c.send(ctx, http.MethodDelete, request{
		path:     "/cart/coupon",
		host:     host,
		language: lang,
		headers:  headers,
		out:      &out,
	})
	if err != nil {
		return nil, cartRefusal(ctx, err)
	}
	if err := servedNamed(named, out.UUID); err != nil {
		return nil, err
	}
	return &out, nil
}
