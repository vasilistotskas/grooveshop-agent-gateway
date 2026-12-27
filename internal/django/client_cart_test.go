package django

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureCartID is the cart every cart fixture serves.
const fixtureCartID = "29eb4495-e018-45e7-b59c-6646302bd4ef"

func TestApplyCouponReturnsUpdatedCart(t *testing.T) {
	var gotMethod, gotCartID, gotGateway string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/cart/coupon", r.URL.Path)
			gotMethod = r.Method
			gotCartID = r.Header.Get("X-Cart-Id")
			gotGateway = r.Header.Get("X-Internal-Gateway")
			assert.NoError(t,
				json.NewDecoder(r.Body).Decode(&gotBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture(t, "cart_with_coupon.json"))
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	cart, err := c.ApplyCoupon(t.Context(),
		"shop.example.test", "el", fixtureCartID, "SAVE10")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, fixtureCartID, gotCartID)
	assert.Equal(t, "test-secret", gotGateway)
	assert.Equal(t, map[string]any{"code": "SAVE10"}, gotBody)

	assert.Equal(t, "92.94", cart.PromotionDiscount.String())
	require.Len(t, cart.AppliedCoupons, 1)
	assert.Equal(t, "SAVE10", cart.AppliedCoupons[0].Code)
	assert.False(t, cart.PromotionFreeShipping)
}

func TestApplyCouponRejectionSurfacesReason(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		reason string
		detail string
	}{
		{
			name:   "expired code",
			status: http.StatusBadRequest,
			body: `{"detail": "The promotion has ended",` +
				` "reason": "discount_code_expired"}`,
			reason: "discount_code_expired",
			detail: "The promotion has ended",
		},
		{
			name:   "unknown code",
			status: http.StatusBadRequest,
			body: `{"detail": "The code does not exist",` +
				` "reason": "discount_code_invalid"}`,
			reason: "discount_code_invalid",
			detail: "The code does not exist",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
			defer srv.Close()

			c := newTestClient(t, srv.URL)
			_, err := c.ApplyCoupon(t.Context(),
				"shop.example.test", "el", fixtureCartID, "X")
			require.Error(t, err)

			var rejected *CouponRejectedError
			require.ErrorAs(t, err, &rejected)
			assert.Equal(t, tc.reason, rejected.Reason)
			assert.Equal(t, tc.detail, rejected.Detail)
			// Generic handlers still classify it as a validation error.
			assert.ErrorIs(t, err, ErrValidation)
		})
	}
}

// A 400 that gives no reason and does not blame the code is not a verdict
// on the coupon.
func TestApplyCouponReasonlessBadRequestStaysAPIError(t *testing.T) {
	_, err := refusingClient(t, []byte(`{"detail": "No.", "code": "invalid"}`)).
		ApplyCoupon(t.Context(), "shop.example.test", "el", fixtureCartID, "X")

	var rejected *CouponRejectedError
	assert.NotErrorAs(t, err, &rejected,
		"a body without a reason must not map to a coupon rejection")
	assert.ErrorIs(t, err, ErrValidation)
}

// Django refuses a code for its form on the field and without a reason
// (cart/serializers/cart.py, CouponApplyRequestSerializer): the code does not
// exist, and is refused as one that does not. One longer than any is refused
// so before Django is asked.
func TestApplyCouponRefusesACodeNoCouponCanHave(t *testing.T) {
	_, err := newTestClient(t, "http://127.0.0.1:1").ApplyCoupon(t.Context(),
		"shop.example.test", "el", fixtureCartID,
		strings.Repeat("X", MaxCouponLength()+1))
	assert.Equal(t, &CouponRejectedError{Reason: "discount_code_invalid",
		Detail: "code is longer than the 40 characters the store takes."}, err)

	_, err = refusingClient(t, fixture(t, "coupon_code_too_long.json")).
		ApplyCoupon(t.Context(), "shop.example.test", "el", fixtureCartID, "X")

	assert.Equal(t, &CouponRejectedError{Reason: "discount_code_invalid",
		Detail: "Επιβεβαιώσατε ότι το πεδίο δεν έχει περισσότερους από 40 " +
			"χαρακτήρες."}, err)
}

func TestRemoveCouponReturnsUpdatedCart(t *testing.T) {
	var gotMethod, gotCartID string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/cart/coupon", r.URL.Path)
			gotMethod = r.Method
			gotCartID = r.Header.Get("X-Cart-Id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture(t, "cart_with_items.json"))
		}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	cart, err := c.RemoveCoupon(t.Context(),
		"shop.example.test", "el", fixtureCartID)
	require.NoError(t, err)

	assert.Equal(t, http.MethodDelete, gotMethod)
	assert.Equal(t, fixtureCartID, gotCartID)
	assert.Empty(t, cart.AppliedCoupons)
	assert.Equal(t, "0.0", cart.PromotionDiscount.String())
}

// Django declares targetPrice a number: it must go on the wire as a JSON
// number, and a restock alert (no target) must not send the key at all.
func TestCreateProductAlertSendsTargetPriceAsNumber(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		target json.Number
		want   string
	}{
		{
			name: "price drop", kind: "price_drop", target: "19.90",
			want: `{"kind":"price_drop","product":7,` +
				`"email":"a@example.test","targetPrice":19.90}`,
		},
		{
			name: "restock", kind: "restock",
			want: `{"kind":"restock","product":7,` +
				`"email":"a@example.test"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw []byte
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "/api/v1/product/alert", r.URL.Path)
					var err error
					raw, err = io.ReadAll(r.Body)
					assert.NoError(t, err)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write(fixture(t, "product_alert_created.json"))
				}))
			defer srv.Close()

			c := newTestClient(t, srv.URL)
			_, err := c.CreateProductAlert(t.Context(),
				"shop.example.test", "el", tc.kind, 7, "a@example.test",
				tc.target)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(raw))
			if tc.target != "" {
				assert.Contains(t, string(raw), `"targetPrice":19.90`,
					"a number, never a quoted string")
			}
		})
	}
}

// Django serves a new guest cart in place of one an anonymous caller
// cannot reach, and adds to that one: a call naming a cart fails when
// another cart answers it.
func TestCartCallsRefuseAnotherCartServedForTheNamedOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(r.URL.Path, "/api/v1/cart/item") &&
				r.Method+" "+r.URL.Path != "PUT /api/v1/cart/item" {
				_, _ = w.Write(fixture(t, "cart_item_created.json"))
				return
			}
			_, _ = w.Write(fixture(t, "cart_empty.json"))
		}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	ctx := t.Context()
	const host, other = "shop.example.test", "6f1c1f3e-2d6a-4b0f-9a3e-2f6d6c1b9a10"

	_, err := c.GetCart(ctx, host, "el", other)
	require.ErrorIs(t, err, ErrCartUnreachable)
	_, err = c.AddCartItem(ctx, host, "el", other, 1, 1, nil)
	require.ErrorIs(t, err, ErrCartUnreachable)
	_, err = c.UpdateCartItem(ctx, host, "el", other, 410, 2)
	require.ErrorIs(t, err, ErrCartUnreachable)
	require.ErrorIs(t, c.ReplaceCartLines(ctx, host, "el", other,
		[]CartLine{{Product: 1, Quantity: 1}}, nil), ErrCartUnreachable)
	_, err = c.ApplyCoupon(ctx, host, "el", other, "SAVE10")
	require.ErrorIs(t, err, ErrCartUnreachable)
	_, err = c.RemoveCoupon(ctx, host, "el", other)
	require.ErrorIs(t, err, ErrCartUnreachable)

	cart, err := c.GetCart(ctx, host, "el", strings.ToUpper(fixtureCartID))
	require.NoError(t, err)
	assert.Equal(t, fixtureCartID, cart.UUID)
	_, err = c.GetCart(ctx, host, "el", "")
	require.NoError(t, err)
}

// An add carries the attribution camelCase, the same shape order create
// sends, so Django records the cart's source; nil leaves the key out.
func TestAddCartItemSendsAttribution(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/cart/item", r.URL.Path)
			assert.Equal(t, "test-secret", r.Header.Get("X-Internal-Gateway"))
			got = nil
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(fixture(t, "cart_item_created.json"))
		}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	ctx := t.Context()
	const host = "shop.example.test"

	_, err := c.AddCartItem(ctx, host, "el", fixtureCartID, 7, 2,
		&Attribution{AgentProtocol: "ucp"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"product": float64(7), "quantity": float64(2),
		"attribution": map[string]any{"agentProtocol": "ucp"},
	}, got)

	_, err = c.AddCartItem(ctx, host, "el", fixtureCartID, 7, 2,
		&Attribution{
			UtmSource: "newsletter", UtmMedium: "email",
			UtmCampaign: "autumn", ClickIDs: []string{"gclid"},
			Referrer: "https://search.example", LandingPath: "/products",
		})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"utmSource": "newsletter", "utmMedium": "email",
		"utmCampaign": "autumn", "clickIds": []any{"gclid"},
		"referrer": "https://search.example", "landingPath": "/products",
	}, got["attribution"])

	_, err = c.AddCartItem(ctx, host, "el", fixtureCartID, 7, 2, nil)
	require.NoError(t, err)
	assert.NotContains(t, got, "attribution")
}

// refusingClient is a client of a Django that refuses every call with a
// 400 and body.
func refusingClient(t *testing.T, body []byte) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(body)
		}))
	t.Cleanup(srv.Close)
	return newTestClient(t, srv.URL)
}

// The list goes out whole, in one call, with the attribution an empty cart
// takes as its source.
func TestReplaceCartLinesSendsTheWholeList(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "PUT /api/v1/cart/item", r.Method+" "+r.URL.Path)
			assert.Equal(t, fixtureCartID, r.Header.Get("X-Cart-Id"))
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			got = append(got, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture(t, "cart_with_items.json"))
		}))
	defer srv.Close()

	require.NoError(t, newTestClient(t, srv.URL).ReplaceCartLines(
		t.Context(), "shop.example.test", "el", fixtureCartID,
		[]CartLine{{Product: 7, Quantity: 2}, {Product: 3, Quantity: 1}},
		&Attribution{AgentProtocol: "ucp"}))

	assert.Equal(t, []map[string]any{{
		"items": []any{
			map[string]any{"product": float64(7), "quantity": float64(2)},
			map[string]any{"product": float64(3), "quantity": float64(1)},
		},
		"attribution": map[string]any{"agentProtocol": "ucp"},
	}}, got)
}

// Django names a refused line by its place, and the body's keys are not in
// the list's order: "10" sorts before "2".
func TestReplaceCartLinesNamesEveryRefusedLine(t *testing.T) {
	c := refusingClient(t,
		fixture(t, "cart_lines_refused.json"))
	var lines []CartLine
	for product := range int64(11) {
		lines = append(lines, CartLine{Product: 100 + product, Quantity: 4})
	}

	err := c.ReplaceCartLines(t.Context(), "shop.example.test", "el",
		fixtureCartID, lines, nil)

	require.ErrorIs(t, err, ErrValidation)
	var refused *CartLinesRefusedError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, []RefusedLine{
		{Product: 101, Quantity: 4,
			Code:   CodeProductUnavailable,
			Detail: "Το προϊόν 'Κούπα' δεν είναι διαθέσιμο."},
		{Product: 102, Quantity: 4,
			Code: CodeInsufficientStock,
			Detail: "Ανεπαρκές απόθεμα για 'Ζυμαρικά'. Διαθέσιμο: 3, " +
				"Ζητήθηκε: 4"},
		{Product: 110, Quantity: 4,
			Code: CodeProductDoesNotExist,
			Detail: `Μη έγκυρο pk "4611686018427387904" - το ` +
				"αντικείμενο δεν υπάρχει."},
	}, refused.Lines)
}

// A refusal that does not name lines of the list that was sent stays the
// APIError it is: nothing is made up of it.
func TestReplaceCartLinesKeepsARefusalOfNoLine(t *testing.T) {
	const why = `[{"message": "No.", "code": "required"}]`
	for name, fields := range map[string]string{
		"the list itself":      `{"items": ` + why + `}`,
		"another member":       `{"attribution": {"utmSource": ` + why + `}}`,
		"a place past the end": `{"items": {"1": {"product": ` + why + `}}}`,
		"no place":             `{"items": {"x": {"product": ` + why + `}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := refusingClient(t,
				[]byte(`{"code": "required", "fields": `+fields+`}`),
			).ReplaceCartLines(t.Context(), "shop.example.test", "el",
				fixtureCartID, []CartLine{{Product: 1, Quantity: 1}}, nil)

			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, "required", apiErr.Code)
		})
	}
}

// Both writes that can meet a full cart say so with the store's limit.
func TestAFullCartIsACartLineLimit(t *testing.T) {
	const host = "shop.example.test"
	calls := map[string]func(*Client) error{
		"AddCartItem": func(c *Client) error {
			_, err := c.AddCartItem(t.Context(), host, "el", fixtureCartID,
				1, 1, nil)
			return err
		},
		"ReplaceCartLines": func(c *Client) error {
			return c.ReplaceCartLines(t.Context(), host, "el", fixtureCartID,
				[]CartLine{{Product: 1, Quantity: 1}}, nil)
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call(refusingClient(t,
				fixture(t, "cart_line_limit.json")))
			assert.Equal(t, &CartLineLimitError{Limit: 100,
				Detail: "Το καλάθι σας χωράει έως 100 διαφορετικά προϊόντα.",
			}, err)
			require.ErrorIs(t, err, ErrValidation)

			for _, body := range []string{
				`{"code": "cart_line_limit", "detail": "Full."}`,
				`{"code": "cart_line_limit", "detail": "Full.", "limit": "x"}`,
			} {
				err = call(refusingClient(t,
					[]byte(body)))
				require.ErrorContains(t, err, "decode cart_line_limit")
				require.NotErrorIs(t, err, ErrValidation)
			}
		})
	}
}
