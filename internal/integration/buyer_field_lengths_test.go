//go:build integration

package integration

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tooLong is a buyer's first name one character past the store's length, and
// what each surface says of it.
var tooLong = strings.Repeat("ώ", 151)

const saysTooLong = "is longer than the 150 characters the store takes."

// A buyer's fields have the store's lengths on every surface: a submission
// past one is refused where it names it, and nothing is stored or asked of
// the store for it.
func TestABuyersFieldsHaveTheStoresLengths(t *testing.T) {
	ctx := t.Context()
	stack := startUCPGateway(t)
	surfaces := surfacesByName(t, stack)
	base := stack.gw.URL + "/acp/checkout_sessions"
	p := newPlatform(t, stack)
	// asks runs a call and requires that it wrote no cart and no checkout.
	unchanged := func(t *testing.T, call func()) {
		t.Helper()
		writes, carts := stack.faults.cartWrites.Load(),
			stack.faults.cartCreates.Load()
		sessions := stack.sessionCount(t)
		call()
		assert.Equal(t, writes, stack.faults.cartWrites.Load())
		assert.Equal(t, carts, stack.faults.cartCreates.Load())
		assert.Equal(t, sessions, stack.sessionCount(t))
	}

	t.Run("acp create", func(t *testing.T) {
		unchanged(t, func() {
			resp, body := acpCall(t, http.MethodPost, base, map[string]any{
				"line_items":   []map[string]any{{"id": "1"}},
				"currency":     "EUR",
				"capabilities": map[string]any{},
				"buyer":        map[string]any{"first_name": tooLong},
			}, uuid.NewString())
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, "invalid", body["code"])
			assert.Equal(t, "$.buyer.first_name", body["param"])
			assert.Contains(t, body["message"], saysTooLong)
		})
	})
	t.Run("acp update and complete", func(t *testing.T) {
		id := surfaces["acp"].ready(t)
		before := stack.storedBytes(t, id)
		buyer := map[string]any{"buyer": map[string]any{
			"first_name": tooLong,
		}, "line_items": []map[string]any{{"id": "1", "quantity": 3}}}
		unchanged(t, func() {
			a := acpAnswer(ctx, base+"/"+id, uuid.NewString(), buyer)
			assert.Equal(t, "not_ready_for_payment", a.status, a.refusal)
			assert.Contains(t, a.text, `"param":"$.buyer.first_name"`)
			assert.Contains(t, a.text, saysTooLong)

			a = surfaces["acp"].answer(ctx, id, uuid.NewString(), buyer)
			assert.Equal(t, "400 invalid", a.refusal)
			assert.Contains(t, string(a.errorBody), saysTooLong)
		})
		assert.Equal(t, before, stack.storedBytes(t, id))
	})
	t.Run("ucp create", func(t *testing.T) {
		unchanged(t, func() {
			refused := refusedCall(t, callTool(t, p.session,
				"create_checkout", map[string]any{
					"meta": p.meta(""), "cart_id": stack.faults.carts.mint(),
					"checkout": map[string]any{"buyer": map[string]any{
						"first_name": tooLong,
					}},
				}))
			assert.Equal(t, "invalid", refused.Code)
			assert.Equal(t, "checkout.buyer.first_name "+saysTooLong,
				refused.Text)
		})
	})
	t.Run("ucp update", func(t *testing.T) {
		id := surfaces["ucp"].ready(t)
		before := stack.storedBytes(t, id)
		unchanged(t, func() {
			refused := refusedCall(t, callTool(t, p.session,
				"update_checkout", map[string]any{
					"meta": p.meta(""), "id": id,
					"checkout": map[string]any{
						"line_items": []any{map[string]any{
							"item": map[string]any{"id": "1"}, "quantity": 3,
						}},
						"buyer": map[string]any{"first_name": tooLong},
					},
				}))
			assert.Equal(t, "invalid", refused.Code)
			assert.Contains(t, refused.Text, saysTooLong)
		})
		assert.Equal(t, before, stack.storedBytes(t, id))
	})
	t.Run("a tool that hands the text to the store", func(t *testing.T) {
		res := callTool(t, p.session, "subscribe_product_alert",
			map[string]any{"productId": 1, "kind": "restock",
				"email": strings.Repeat("a", 250) + "@example.test"})
		require.True(t, res.IsError)
		text := res.Content[0].(*mcp.TextContent).Text
		assert.Contains(t, text, `"code":"invalid"`)
		assert.Contains(t, text, "email is longer than the 254 characters")
	})
}

// A region is named by its code or its name on every surface, however long
// the name is, and is held by the store's code.
func TestARegionIsNamedByItsNameOnEverySurface(t *testing.T) {
	stack := startUCPGateway(t)
	base := stack.gw.URL + "/acp/checkout_sessions"
	p := newPlatform(t, stack)
	address := func(region string) map[string]any {
		return map[string]any{
			"name": "Μαρία Παπαδοπούλου", "line_one": "Τσιμισκή 12",
			"city": "Θεσσαλονίκη", "state": region, "country": "GR",
			"postal_code": "54624",
		}
	}
	lines := []any{map[string]any{
		"item": map[string]any{"id": "1"}, "quantity": 1,
	}}
	regionOf := func(t *testing.T, id any) string {
		t.Helper()
		return stack.storedSession(t, id.(string)).Fulfillment.RegionID
	}
	for _, name := range []string{
		"Κεντρική Μακεδονία", "Central Macedonia", " κεντρικη μακεδονια ",
	} {
		t.Run("acp "+name, func(t *testing.T) {
			resp, body := acpCall(t, http.MethodPost, base, map[string]any{
				"line_items": []map[string]any{{"id": "1"}}, "currency": "EUR",
				"capabilities":        map[string]any{},
				"fulfillment_details": map[string]any{"address": address(name)},
			}, uuid.NewString())
			require.Equal(t, http.StatusCreated, resp.StatusCode, body)
			assert.Equal(t, "GR-17", regionOf(t, body["id"]))

			id := body["id"].(string)
			for _, state := range []string{"GR-14", name} {
				resp, body = acpCall(t, http.MethodPost, base+"/"+id,
					map[string]any{"fulfillment_details": map[string]any{
						"address": address(state),
					}}, uuid.NewString())
				require.Equal(t, http.StatusOK, resp.StatusCode, body)
			}
			assert.Equal(t, "GR-17", regionOf(t, id))
		})
		t.Run("ucp "+name, func(t *testing.T) {
			res := callTool(t, p.session, "create_checkout", map[string]any{
				"meta": p.meta(""), "checkout": map[string]any{
					"line_items": lines, "fulfillment": shipTo(name),
				},
			})
			require.False(t, res.IsError, "%v", res.Content)
			id := structured(t, res)["id"]
			require.NotNil(t, id, structured(t, res))
			assert.Equal(t, "GR-17", regionOf(t, id))

			for _, region := range []string{"GR-14", name} {
				res = callTool(t, p.session, "update_checkout", map[string]any{
					"meta": p.meta(""), "id": id, "checkout": map[string]any{
						"line_items": lines, "fulfillment": shipTo(region),
					},
				})
				require.False(t, res.IsError, "%v", res.Content)
			}
			assert.Equal(t, "GR-17", regionOf(t, id))
		})
	}
}
