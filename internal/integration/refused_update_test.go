//go:build integration

package integration

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
)

// shortLine is what both protocols say of the line the fake refuses for
// stock (checkoutFaults.lineShort).
const shortLine = "Product 1: Not enough stock for 'Ζυμαρικά'. " +
	"Available: 0, Requested: 3. Lower its quantity, or leave the product " +
	"out."

// An update whose lines the store refuses changes nothing, and is answered
// with the checkout as it is stored, which names the refused product: as
// UCP's incomplete checkout, and as ACP's session with a MessageError. The
// buyer the refused update sent is not in it.
func TestARefusedUpdateAnswersWithTheCheckoutAsItIs(t *testing.T) {
	stack := startUCPGateway(t)
	ctx := t.Context()

	t.Run("ucp", func(t *testing.T) {
		surface := surfacesByName(t, stack)["ucp"]
		id := surface.ready(t)
		before := stack.storedBytes(t, id)
		stack.faults.lineShort.Store(true)
		t.Cleanup(func() { stack.faults.lineShort.Store(false) })
		p := newPlatform(t, stack)

		res := callTool(t, p.session, "update_checkout", map[string]any{
			"meta": p.meta(""), "id": id,
			"checkout": map[string]any{
				"line_items": []any{map[string]any{
					"item": map[string]any{"id": "1"}, "quantity": 3,
				}},
				"buyer": map[string]any{"email": otherBuyerEmail},
			},
		})

		out := structured(t, res)
		assert.Equal(t, id, out["id"])
		assert.Equal(t, "incomplete", out["status"])
		assert.Equal(t, []any{map[string]any{
			"type": "error", "code": "out_of_stock",
			"severity": "recoverable", "path": "$.line_items[0]",
			"content": shortLine,
		}}, out["messages"])
		assert.NotEqual(t, otherBuyerEmail,
			out["buyer"].(map[string]any)["email"])
		assert.Equal(t, before, stack.storedBytes(t, id))

		stack.faults.lineShort.Store(false)
		assert.Equal(t, "completed",
			surface.complete(ctx, id, uuid.NewString(), nil))
	})

	t.Run("acp", func(t *testing.T) {
		base := stack.gw.URL + "/acp/checkout_sessions"
		id := acpReady(t, base)
		before := stack.storedBytes(t, id)
		stack.faults.lineShort.Store(true)
		t.Cleanup(func() { stack.faults.lineShort.Store(false) })
		update := map[string]any{
			"line_items": []map[string]any{{"id": "1", "quantity": 3}},
			"buyer":      map[string]any{"email": otherBuyerEmail},
		}
		key := uuid.NewString()

		resp, out := acpCall(t, http.MethodPost, base+"/"+id, update, key)

		require.Equal(t, http.StatusOK, resp.StatusCode, "%v", out)
		assert.Equal(t, id, out["id"])
		assert.Equal(t, "not_ready_for_payment", out["status"])
		assert.Equal(t, []any{map[string]any{
			"type": "error", "code": "out_of_stock",
			"param": "$.line_items", "resolution": "recoverable",
			"content_type": "plain", "content": shortLine +
				" This Idempotency-Key keeps this answer for 24 hours: " +
				"send a new attempt with a new key.",
		}}, out["messages"])
		assert.NotEqual(t, otherBuyerEmail,
			out["buyer"].(map[string]any)["email"])
		assert.Equal(t, before, stack.storedBytes(t, id))

		// The key keeps the answer, though the stock is back.
		stack.faults.lineShort.Store(false)
		resp, again := acpCall(t, http.MethodPost, base+"/"+id, update, key)
		assert.Equal(t, "true", resp.Header.Get("Idempotent-Replayed"))
		assert.Equal(t, out, again)
		_, fresh := acpCall(t, http.MethodPost, base+"/"+id, update,
			uuid.NewString())
		assert.Equal(t, "ready_for_payment", fresh["status"])
	})
}

// "If the Business receives a new Update Checkout request [while the order
// is being placed], it MUST leave the Checkout unchanged and return the
// current Checkout with a recoverable error Message."
func TestAnUpdateWhileTheOrderIsPlacedReturnsTheCheckout(t *testing.T) {
	stack := startUCPGateway(t)
	id := surfacesByName(t, stack)["ucp"].ready(t)
	stack.become(t, id, func(s *checkout.Session) {
		s.Status = checkout.StatusCompleteInProgress
		s.UpdatedAt = time.Now()
	})
	before := stack.storedBytes(t, id)
	p := newPlatform(t, stack)

	res := callTool(t, p.session, "update_checkout", map[string]any{
		"meta": p.meta(""), "id": id,
		"checkout": map[string]any{"line_items": []any{map[string]any{
			"item": map[string]any{"id": "1"}, "quantity": 3,
		}}},
	})

	out := structured(t, res)
	assert.Equal(t, id, out["id"])
	assert.Equal(t, "complete_in_progress", out["status"])
	refused := refusedCall(t, res)
	assert.Equal(t, "conflict", refused.Code)
	assert.Equal(t, "recoverable", refused.Severity)
	assert.Equal(t, before, stack.storedBytes(t, id))
}

// A refused complete shows no checkout: the total it would show is the
// store's new one, and showing it stores it for the next order. So the same
// call sent again, by a platform that lost the answer, is refused again and
// never orders at a total nobody saw.
func TestARefusedCompleteShowsNoTotal(t *testing.T) {
	stack := startUCPGateway(t)
	id := surfacesByName(t, stack)["ucp"].ready(t)
	shown := stack.storedSession(t, id).Shown
	// The payment method's fee is no longer waived: the total grows.
	stack.faults.codFee.Store(true)
	t.Cleanup(func() { stack.faults.codFee.Store(false) })
	p := newPlatform(t, stack)
	key := uuid.NewString()

	for range 2 {
		res := callTool(t, p.session, "complete_checkout", map[string]any{
			"meta": p.meta(key), "id": id,
			"checkout": map[string]any{"payment": map[string]any{}},
		})
		refused := refusedCall(t, res)
		assert.Equal(t, "total_changed", refused.Code)
		assert.Equal(t, "recoverable", refused.Severity)
		out := structured(t, res)
		assert.Equal(t, "error", out["ucp"].(map[string]any)["status"])
		assert.NotContains(t, out, "totals")
		assert.Equal(t, shown, stack.storedSession(t, id).Shown)
	}
	assert.Zero(t, stack.faults.ordersPlaced.Load())
}
