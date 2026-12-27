//go:build integration

package integration

import (
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A checkout whose cart holds nothing (its shopper emptied it on the
// storefront) is not ready, whatever its stored status says, and is told
// where its items go. A complete of it orders nothing, and lines sent with an
// update settle it.
func TestACheckoutOfAnEmptyCartIsNotReady(t *testing.T) {
	stack := startUCPGateway(t)
	for _, surface := range completionSurfaces(t, stack) {
		t.Run(surface.name, func(t *testing.T) {
			ctx := t.Context()
			id := surface.ready(t)
			creates := stack.faults.orderCreates.Load()
			setFault(t, &stack.faults.cartEmpty)

			read := surface.read(ctx, id)

			if surface.name == "ucp" {
				said := ucpMessage(t, stack, id)
				assert.Equal(t, "incomplete", read.status)
				assert.Equal(t, map[string]any{
					"type": "error", "code": "missing",
					"severity": "recoverable", "path": "$.line_items",
					"content": "The checkout's cart holds no items: send " +
						"the ones to buy in line_items with update_checkout.",
				}, said)
				assert.Contains(t, read.text, said["content"])
			} else {
				assert.Equal(t, "not_ready_for_payment", read.status)
				assert.JSONEq(t, `[{"type":"error","code":"missing",`+
					`"param":"$.line_items","content_type":"plain",`+
					`"resolution":"requires_buyer_input","content":`+
					`"The session's cart holds no items. Send the ones to `+
					`buy in line_items with an update."}]`, read.text)
			}

			refused := surface.answer(ctx, id, uuid.NewString(), nil)
			assert.Contains(t, refused.refusal, "missing")
			assert.Equal(t, creates, stack.faults.orderCreates.Load())

			updated := surface.updateLines(ctx, id)
			assert.Equal(t, []string{"1"}, updated.products, updated.refusal)
			assert.NotContains(t, updated.text, "holds no items")
		})
	}
}

// ucpMessage is the first message of a UCP checkout.
func ucpMessage(t *testing.T, stack ucpStack, id string) map[string]any {
	t.Helper()
	p := newPlatform(t, stack)
	out := structured(t, callTool(t, p.session, "get_checkout",
		map[string]any{"meta": p.meta(""), "id": id}))
	messages, _ := out["messages"].([]any)
	require.NotEmpty(t, messages)
	return messages[0].(map[string]any)
}

// ACP's schema takes an empty line_items on an update, which empties the
// cart: the answer says that the session cannot be paid and why, not that it
// is ready.
func TestAnACPUpdateThatEmptiesTheCartIsNotReady(t *testing.T) {
	stack := startUCPGateway(t)
	base := stack.gw.URL + "/acp/checkout_sessions"
	id := acpReady(t, base)

	a := acpAnswer(t.Context(), base+"/"+id, uuid.NewString(),
		map[string]any{"line_items": []any{}})

	assert.Equal(t, "not_ready_for_payment", a.status, a.refusal)
	assert.Empty(t, a.products)
	assert.Contains(t, a.text, `"param":"$.line_items"`)
	assert.True(t, stack.faults.cartEmpty.Load(), "the store took the list")
}

// Lines the store refuses leave the cart as it was: still empty.
func TestARefusedUpdateOfAnEmptyCartLeavesItEmpty(t *testing.T) {
	stack := startUCPGateway(t)
	base := stack.gw.URL + "/acp/checkout_sessions"
	id := acpReady(t, base)
	update := func(items []any) surfaceAnswer {
		return acpAnswer(t.Context(), base+"/"+id, uuid.NewString(),
			map[string]any{"line_items": items})
	}
	require.Empty(t, update([]any{}).products)
	setFault(t, &stack.faults.lineShort)

	refused := update([]any{map[string]any{"id": "1", "quantity": 3}})

	assert.Equal(t, "not_ready_for_payment", refused.status, refused.refusal)
	assert.Contains(t, refused.text, "out_of_stock")
	assert.Empty(t, refused.products)
	assert.Contains(t, refused.text, "holds no items")
}

// A UCP checkout started on an empty cart needs its lines beside the rest:
// its text says so too.
func TestACheckoutStartedOnAnEmptyCartSaysItNeedsItems(t *testing.T) {
	stack := startUCPGateway(t)
	setFault(t, &stack.faults.cartEmpty)
	p := newPlatform(t, stack)

	res := callTool(t, p.session, "create_checkout", map[string]any{
		"meta": p.meta(""), "cart_id": stack.faults.carts.mint(),
		"checkout": map[string]any{},
	})

	out := structured(t, res)
	assert.Equal(t, "incomplete", out["status"])
	assert.Empty(t, out["line_items"])
	text := res.Content[0].(*mcp.TextContent).Text
	assert.Contains(t, text, "still needed: ")
	assert.Contains(t, text, "The checkout's cart holds no items")
}
