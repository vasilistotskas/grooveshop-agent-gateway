//go:build integration

package integration

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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
			"content": shortLine + " Nothing of this update was applied: " +
				"the checkout and its cart are as they were",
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
				" This idempotency key keeps this answer for 24 hours: " +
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
// current Checkout with a recoverable error Message." The completion really
// runs here: it holds the checkout's lock while the store has the order, so
// the call cannot take it. A cancel is answered the same way.
func TestAnUpdateWhileTheOrderIsPlacedReturnsTheCheckout(t *testing.T) {
	stack := startUCPGateway(t)
	ctx := t.Context()
	surface := surfacesByName(t, stack)["ucp"]
	id := surface.ready(t)
	p := newPlatform(t, stack)
	held := stack.hold(t, "POST /api/v1/order", 1)[0]
	completed := make(chan surfaceAnswer, 1)
	go func() {
		completed <- surface.answer(ctx, id, uuid.NewString(), nil)
	}()
	await(t, held, "the completion's order")
	before := stack.storedBytes(t, id)

	for tool, args := range map[string]map[string]any{
		"update_checkout": {"meta": p.meta(""), "id": id,
			"checkout": map[string]any{"line_items": []any{map[string]any{
				"item": map[string]any{"id": "1"}, "quantity": 3,
			}}}},
		"cancel_checkout": {"meta": p.meta(uuid.NewString()), "id": id},
	} {
		res := callTool(t, p.session, tool, args)

		refused := refusedCall(t, res)
		assert.Equal(t, "conflict", refused.Code, tool)
		assert.Equal(t, "recoverable", refused.Severity, tool)
		assert.Contains(t, refused.Text, "in progress or unconfirmed", tool)
		out := structured(t, res)
		assert.Equal(t, id, out["id"], tool)
		assert.Equal(t, "complete_in_progress", out["status"], tool)
		assert.NotEmpty(t, out["line_items"], tool)
	}
	assert.Equal(t, before, stack.storedBytes(t, id))

	held.open()
	assert.Equal(t, "completed", (<-completed).status)
}

// An open checkout another request is at work on is shown too, and says
// that the call did nothing. When its total changed since, which only the
// lock's holder may store, there is no checkout to show.
func TestAnUpdateOfABusyCheckoutReturnsIt(t *testing.T) {
	stack := startUCPGateway(t)
	id := surfacesByName(t, stack)["ucp"].ready(t)
	p := newPlatform(t, stack)
	require.NoError(t, stack.rdb.Set(t.Context(), lockRedisKey(id),
		"another request", time.Minute).Err())
	before := stack.storedBytes(t, id)
	update := func() map[string]any {
		res := callTool(t, p.session, "update_checkout", map[string]any{
			"meta": p.meta(""), "id": id,
			"checkout": map[string]any{"line_items": []any{map[string]any{
				"item": map[string]any{"id": "1"}, "quantity": 3,
			}}},
		})
		refused := refusedCall(t, res)
		assert.Equal(t, "conflict", refused.Code)
		assert.Contains(t, refused.Text, "this call did nothing")
		return structured(t, res)
	}

	out := update()
	assert.Equal(t, id, out["id"])
	assert.Equal(t, "incomplete", out["status"])

	stack.faults.codFee.Store(true)
	t.Cleanup(func() { stack.faults.codFee.Store(false) })
	out = update()
	assert.Equal(t, "error", out["ucp"].(map[string]any)["status"])
	assert.NotContains(t, out, "totals")
	assert.Equal(t, before, stack.storedBytes(t, id))
}

// An update that outlived its lock is refused while another request has the
// checkout, and the total it would show is another than the one stored.
// Storing it would make that request's own save fail, after its lines were
// written. So nothing is stored, and no checkout is shown: UCP answers the
// refusal alone, ACP that the session is busy, which frees the key.
func TestARefusedUpdateStoresNothingOverAnothersLock(t *testing.T) {
	want := map[string]string{
		"acp": "409 idempotency_in_flight", "ucp": "out_of_stock",
	}
	for name, refusal := range want {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			stack := startUCPGateway(t)
			surface := surfacesByName(t, stack)[name]
			id := surface.ready(t)
			held := stack.hold(t, "PUT /api/v1/cart/item", 1)[0]
			updated := make(chan surfaceAnswer, 1)
			go func() { updated <- surface.updateLines(ctx, id) }()
			await(t, held, "the update's lines")
			stack.lapse(t, lockRedisKey(id))
			require.NoError(t, stack.rdb.Set(ctx, lockRedisKey(id),
				"another request", time.Minute).Err())
			before := stack.storedBytes(t, id)
			stack.faults.lineShort.Store(true)
			stack.faults.codFee.Store(true)

			held.open()
			answer := <-updated

			assert.Empty(t, answer.status)
			assert.Contains(t, answer.refusal, refusal)
			assert.Equal(t, before, stack.storedBytes(t, id))
		})
	}
}

// An update that was stored and then lost its lock does not store the total
// it would show over the next holder either. It says that it was stored.
func TestAStoredUpdateWhoseLockIsAnothersSaysItIsStored(t *testing.T) {
	ctx := t.Context()
	stack := startUCPGateway(t)
	surface := surfacesByName(t, stack)["ucp"]
	id := surface.ready(t)
	// The render's quote, the first call after the update's save.
	held := stack.hold(t, "POST /api/v1/cart/quote", 1)[0]
	updated := make(chan surfaceAnswer, 1)
	go func() { updated <- surface.update(ctx, id) }()
	await(t, held, "the render's quote")
	stack.lapse(t, lockRedisKey(id))
	require.NoError(t, stack.rdb.Set(ctx, lockRedisKey(id),
		"another request", time.Minute).Err())
	before := stack.storedBytes(t, id)
	stack.faults.codFee.Store(true)

	held.open()
	refused := ucpRefusal(t, (<-updated).refusal)

	assert.Equal(t, "conflict", refused.Code)
	assert.Contains(t, refused.Text, "this update was stored")
	assert.Equal(t, before, stack.storedBytes(t, id))
	assert.Equal(t, otherBuyerEmail, stack.storedSession(t, id).Buyer.Email)
}

// A refused complete is answered with the checkout as it is now, the
// refusal first: the total it shows is stored, and the next complete places
// the order at it. The same call sent again, by a platform that lost the
// answer, is answered the same and orders nothing.
func TestARefusedCompleteShowsTheTotalNow(t *testing.T) {
	stack := startUCPGateway(t)
	id := surfacesByName(t, stack)["ucp"].ready(t)
	// The payment method's fee is no longer waived: the total grows.
	stack.faults.codFee.Store(true)
	t.Cleanup(func() { stack.faults.codFee.Store(false) })
	p := newPlatform(t, stack)
	total := fixtureShownTotal.Amount + 450
	complete := func(t *testing.T, key string) *mcp.CallToolResult {
		t.Helper()
		return callTool(t, p.session, "complete_checkout", map[string]any{
			"meta": p.meta(key), "id": id,
			"checkout": map[string]any{"payment": map[string]any{}},
		})
	}
	key := uuid.NewString()

	first := complete(t, key)

	out := structured(t, first)
	assert.Equal(t, id, out["id"])
	assert.Equal(t, "incomplete", out["status"])
	assert.Equal(t, []any{map[string]any{
		"type": "error", "code": "total_changed", "severity": "recoverable",
		"content": "the store's total for this checkout is no longer the " +
			"one it showed, so no order was placed; confirm the total now " +
			"with the buyer, then complete." + checkout.RefusalKept,
	}}, out["messages"])
	assert.Contains(t, out["totals"], map[string]any{
		"type": "total", "amount": float64(total),
	})
	assert.Equal(t, total, stack.storedSession(t, id).Shown.Total.Amount)

	again := complete(t, key)
	assert.Equal(t, out, structured(t, again))
	assert.Equal(t, first.Content, again.Content)
	assert.Zero(t, stack.faults.ordersPlaced.Load())

	assert.Equal(t, "completed",
		structured(t, complete(t, uuid.NewString()))["status"])
	assert.Equal(t, map[string]any{
		"amount": float64(total), "currency": fixtureShownTotal.Currency,
	}, (*stack.faults.lastOrder.Load())["expectedTotal"])
}
