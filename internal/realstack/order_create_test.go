//go:build realstack

package realstack

import (
	"fmt"
	"maps"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What Django does at order creation with what a checkout sends, from
// its own code: a street line it cannot split and a cart that is not the
// one the checkout showed are refused, placing nothing, and the checkout
// says what to change; a pickup order goes to the point it names.

// assertOrdersOfCheckout checks how many orders Django keeps for an agent
// checkout.
func assertOrdersOfCheckout(t *testing.T, checkout string, want int) {
	t.Helper()
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import schema_context
from order.models.order import Order
with schema_context("demostore"):
    placed = Order.objects.filter(agent_checkout=%q).count()
    assert placed == %d, placed
`, checkout, want))
}

// messageAt is the checkout message at path, nil when there is none.
func messageAt(payload map[string]any, path string) map[string]any {
	messages, _ := payload["messages"].([]any)
	for _, m := range messages {
		if msg := m.(map[string]any); msg["path"] == path {
			return msg
		}
	}
	return nil
}

// updateWith replaces a checkout of one unit of product with submit.
func updateWith(
	t *testing.T, s *mcp.ClientSession, id, product string,
	submit map[string]any,
) map[string]any {
	t.Helper()
	checkout := map[string]any{"line_items": []any{map[string]any{
		"item": map[string]any{"id": product}, "quantity": 1,
	}}}
	maps.Copy(checkout, submit)
	return structured(t, call(t, s, "update_checkout", map[string]any{
		"meta": meta(""), "id": id, "checkout": checkout,
	}))
}

// Django splits the one street line into its street and house number, and
// refuses a line without a number (street_number_missing). The completion
// places nothing and answers the checkout incomplete with Django's code at
// the street line, which stays until the address changes; then the order
// is placed.
func TestAStreetLineWithoutItsNumberIsRefusedAtTheLine(t *testing.T) {
	const streetPath = "$.fulfillment.methods[0].destinations[0].street_address"
	s := connect(t, "")
	product := productID(t, s)
	created := structured(t, call(t, s, "create_checkout", map[string]any{
		"meta": meta(""), "checkout": map[string]any{
			"line_items": []any{map[string]any{
				"item": map[string]any{"id": product}, "quantity": 1,
			}},
		},
	}))
	id := created["id"].(string)
	submit := payOnDelivery(t)
	submit["fulfillment"] = deliveryTo(t, "Πανεπιστημίου", "GR")
	updated := updateWith(t, s, id, product, submit)
	require.Equal(t, "ready_for_complete", updated["status"],
		"the gateway leaves the split to Django: %v", updated["messages"])

	refused := structured(t, completeOnDelivery(t, s, id))

	assert.Equal(t, "incomplete", refused["status"])
	msg := messageAt(refused, streetPath)
	require.NotNil(t, msg, "%v", refused["messages"])
	assert.Equal(t, "street_number_missing", msg["code"])
	assertOrdersOfCheckout(t, id, 0)
	read := structured(t, call(t, s, "get_checkout", map[string]any{
		"meta": meta(""), "id": id,
	}))
	assert.Equal(t, "incomplete", read["status"], "kept until it changes")
	assert.NotNil(t, messageAt(read, streetPath))

	fixed := updateWith(t, s, id, product, payOnDelivery(t))
	require.Equal(t, "ready_for_complete", fixed["status"],
		"%v", fixed["messages"])
	done := structured(t, completeOnDelivery(t, s, id))
	require.Equal(t, "completed", done["status"])
	assertOrdersOfCheckout(t, id, 1)
}

// A checkout's order is placed only from the cart it showed: Django
// compares the cart digest the checkout stored with the cart's own, under
// the cart's lock, and refuses another cart with 409 cart_changed before
// it compares the total. The cart is written in Django, as the storefront
// writes a cart the buyer claimed. Nothing is placed, a read shows and
// stores the cart now, and the next completion places it.
func TestACartWrittenAfterItsCheckoutShowedItIsNotOrdered(t *testing.T) {
	s := connect(t, "")
	cart := cartWith(t, s, productID(t, s))
	created := checkoutOn(t, s, cart, payOnDelivery(t))
	require.Equal(t, "ready_for_complete", created["status"],
		"%v", created["messages"])
	id := created["id"].(string)
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import schema_context
from cart.models import Cart
with schema_context("demostore"):
    item = Cart.objects.get(uuid=%q).items.get()
    item.quantity = 2
    item.save(update_fields=["quantity"])
`, cart))

	text := ucpRefusal(t, completeOnDelivery(t, s, id))

	assert.Contains(t, text, `"code":"cart_changed"`)
	assertOrdersFromCart(t, cart, 0)
	// A retry under another key sends the cart the checkout stored, and
	// is refused again.
	assert.Contains(t, ucpRefusal(t, completeOnDelivery(t, s, id)),
		`"code":"cart_changed"`)

	read := structured(t, call(t, s, "get_checkout", map[string]any{
		"meta": meta(""), "id": id,
	}))
	require.Equal(t, "ready_for_complete", read["status"],
		"%v", read["messages"])
	lines := read["line_items"].([]any)
	require.Len(t, lines, 1)
	assert.EqualValues(t, 2, lines[0].(map[string]any)["quantity"],
		"the read shows the cart as it is now")
	done := structured(t, completeOnDelivery(t, s, id))
	require.Equal(t, "completed", done["status"])
	assertOrdersFromCart(t, cart, 1)
}

// An order accepts the versions of the terms of use and privacy policy
// its checkout linked, and Django records them with it. The store edits
// its terms in Django after the checkout read them: the order is refused
// with 409 legal_document_changed, placing nothing; a complete before the
// next read sends no order; the read links the edited terms, and the
// order placed then records them.
func TestTermsEditedAfterTheCheckoutLinkedThemAreNotAccepted(t *testing.T) {
	const edited = "Edited after the checkout linked the terms."
	s := connect(t, "")
	cart := cartWith(t, s, productID(t, s))
	created := checkoutOn(t, s, cart, payOnDelivery(t))
	require.Equal(t, "ready_for_complete", created["status"],
		"%v", created["messages"])
	id := created["id"].(string)
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import schema_context
from page_config.models import ContentPage
with schema_context("demostore"):
    text = ContentPage.objects.get(slug="terms").translations.get(
        language_code="el")
    text.body = (text.body or "") + "<p>%s</p>"
    text.save(update_fields=["body"])
`, edited))

	refused := ucpRefusal(t, completeOnDelivery(t, s, id))

	assert.Contains(t, refused, `"code":"legal_document_changed"`)
	assertOrdersFromCart(t, cart, 0)
	// The versions Django refused are not sent again.
	again := ucpRefusal(t, completeOnDelivery(t, s, id))
	assert.Contains(t, again, `"code":"missing"`)
	assert.Contains(t, again, "has not linked the store's terms of use")
	assertOrdersFromCart(t, cart, 0)

	read := structured(t, call(t, s, "get_checkout", map[string]any{
		"meta": meta(""), "id": id,
	}))
	require.Equal(t, "ready_for_complete", read["status"],
		"%v", read["messages"])
	done := structured(t, completeOnDelivery(t, s, id))
	require.Equal(t, "completed", done["status"])
	assertOrdersFromCart(t, cart, 1)
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import schema_context
from order.models.order import Order
with schema_context("demostore"):
    order = Order.objects.get(agent_checkout=%q)
    accepted = {
        a.document.page.slug: a.document
        for a in order.legal_acceptances.select_related("document__page")
    }
    assert sorted(accepted) == ["privacy", "terms"], sorted(accepted)
    assert accepted["terms"].language_code == "el", accepted["terms"]
    assert %q in accepted["terms"].body, "the edited terms are recorded"
`, id, edited))
}

// pickupAt is the fulfillment extension's member choosing the pickup
// method, its only one, at the point a location id names.
func pickupAt(location string) map[string]any {
	return map[string]any{"methods": []any{map[string]any{
		"type": "pickup", "line_item_ids": []any{},
		"selected_destination_id": location,
	}}}
}

// assertPickupOrder checks the order Django placed for a checkout: a
// pickup at a point of carrier, delivered to the point's address from the
// store's catalogue.
func assertPickupOrder(t *testing.T, checkout, carrier, address string) {
	t.Helper()
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import schema_context
from order.models.order import Order
with schema_context("demostore"):
    order = Order.objects.get(agent_checkout=%q)
    assert order.shipping_kind == "pickup_point", order.shipping_kind
    assert order.shipping_provider.code == %q, order.shipping_provider.code
    placed = f"{order.street} {order.street_number}"
    assert placed == %q, placed
`, checkout, carrier, address))
}

// A pickup order sends Django the point and no address: Django delivers
// to the point's address in its catalogue. The quote carries the same
// point, so the order's cart digest is the one the checkout showed. Each
// carrier's point is selected by the id this business gives it, shown by
// the name the catalogue holds, and ordered to.
func TestUCPPickupOrdersGoToThePoint(t *testing.T) {
	s := connect(t, "")
	product := productID(t, s)
	for _, tc := range []struct {
		name, location, carrier, pointName, address string
		// payment is how the order is paid: ACS takes cash on delivery,
		// BOX NOW never cash (its lockers meet no courier), so its order
		// is paid online and awaits a payment page this stack cannot open.
		payment map[string]any
		placed  func(t *testing.T, res *mcp.CallToolResult)
	}{{
		name: "an ACS Smartpoint", location: "acs:GR:RST:1",
		carrier: "acs", pointName: "Real-stack Smartpoint",
		address: "Πανεπιστημίου 30",
		payment: map[string]any{"payment": cashOnDelivery},
		placed: func(t *testing.T, res *mcp.CallToolResult) {
			require.Equal(t, "completed", structured(t, res)["status"])
		},
	}, {
		name: "a BOX NOW locker", location: "boxnow:GR:9001",
		carrier: "boxnow", pointName: "Real-stack locker",
		address: "Σταδίου 10",
		payment: map[string]any{"pay_way_id": onlinePayWay(t, s)},
		placed: func(t *testing.T, res *mcp.CallToolResult) {
			assert.Contains(t, ucpRefusal(t, res),
				"its payment link could not be created")
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			created := structured(t, call(t, s, "create_checkout",
				map[string]any{"meta": meta(""), "checkout": map[string]any{
					"line_items": []any{map[string]any{
						"item": map[string]any{"id": product}, "quantity": 1,
					}},
				}}))
			id := created["id"].(string)
			submit := map[string]any{
				"buyer": buyer, "fulfillment": pickupAt(tc.location),
			}
			maps.Copy(submit, tc.payment)
			updated := updateWith(t, s, id, product, submit)
			require.Equal(t, "ready_for_complete", updated["status"],
				"%v", updated["messages"])
			methods := updated["fulfillment"].(map[string]any)["methods"]
			pickup := methods.([]any)[1].(map[string]any)
			assert.Equal(t, tc.location, pickup["selected_destination_id"])
			shown := false
			for _, d := range pickup["destinations"].([]any) {
				dest := d.(map[string]any)
				if dest["id"] == tc.location {
					shown = true
					assert.Equal(t, tc.pointName, dest["name"])
				}
			}
			assert.True(t, shown, "the selected point is listed")

			// The spec requires `payment` on a complete: none named keeps
			// the checkout's own method.
			tc.placed(t, call(t, s, "complete_checkout", map[string]any{
				"meta": meta(uuid.NewString()), "id": id,
				"checkout": map[string]any{"payment": map[string]any{}},
			}))
			assertPickupOrder(t, id, tc.carrier, tc.address)
		})
	}
}

// Django takes a cart's list whole or not at all, and names each line it
// refuses by its place. The gateway tells the platform each product and
// why, and the checkout keeps the lines it had.
func TestARefusedListNamesItsProductsAndChangesNothing(t *testing.T) {
	const unknown = "4611686018427387904"
	s := connect(t, "")
	product := productID(t, s)
	line := func(id string, quantity int) map[string]any {
		return map[string]any{
			"item": map[string]any{"id": id}, "quantity": quantity,
		}
	}
	created := structured(t, call(t, s, "create_checkout", map[string]any{
		"meta":     meta(""),
		"checkout": map[string]any{"line_items": []any{line(product, 1)}},
	}))

	refused := structured(t, call(t, s, "update_checkout", map[string]any{
		"meta": meta(""), "id": created["id"],
		"checkout": map[string]any{"line_items": []any{
			line(unknown, 1), line(product, 1000000),
		}},
	}))

	assert.Equal(t, created["line_items"], refused["line_items"])
	said := map[string]any{}
	for _, m := range refused["messages"].([]any)[:2] {
		message := m.(map[string]any)
		said[message["code"].(string)] = message["path"]
	}
	assert.Equal(t, map[string]any{
		"item_unavailable":   "$.line_items",
		"quantity_too_large": "$.line_items[0]",
	}, said)
}

// A cart holds a limited number of different products (Django's
// CART_MAX_LINES). A longer list is refused by its length, with the limit
// the platform is told: the one member of that answer nothing else checks
// against a real Django.
func TestAListLongerThanACartNamesTheStoresLimit(t *testing.T) {
	const limit = 100
	s := connect(t, "")
	lines := make([]any, 0, limit+1)
	for id := 1; id <= limit+1; id++ {
		lines = append(lines, map[string]any{
			"item": map[string]any{"id": strconv.Itoa(id)}, "quantity": 1,
		})
	}

	refused := ucpRefusal(t, call(t, s, "create_checkout", map[string]any{
		"meta": meta(""), "checkout": map[string]any{"line_items": lines},
	}))

	assert.Contains(t, refused, `"code":"cart_line_limit"`)
	assert.Contains(t, refused, fmt.Sprintf(
		"A cart holds at most %d different products", limit))
}
