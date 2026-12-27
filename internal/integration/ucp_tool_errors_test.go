//go:build integration

package integration

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// ucpRefusal is what a UCP tool says of a refused call: the one message of
// the spec's error response, or the message a refused update or cancel
// puts first in the checkout it answers (carriedRefusal).
func ucpRefusal(t *testing.T, refusal string) ucp.Message {
	t.Helper()
	var said struct {
		ucp.Message
		Messages []ucp.Message `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(refusal), &said),
		"no UCP refusal: %s", refusal)
	if said.Messages == nil {
		require.NotEmpty(t, said.Code, "no UCP refusal: %s", refusal)
		return said.Message
	}
	require.Len(t, said.Messages, 1, "%s", refusal)
	return said.Messages[0]
}

// refusedCall is ucpRefusal of a tool's result.
func refusedCall(t *testing.T, res *mcp.CallToolResult) ucp.Message {
	t.Helper()
	require.False(t, res.IsError, "a refusal is a result: %v", res.Content)
	var out struct {
		Messages []ucp.Message `json:"messages"`
	}
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotEmpty(t, out.Messages, "%s", raw)
	require.Equal(t, "error", out.Messages[0].Type, "%s", raw)
	return out.Messages[0]
}

// A checkout id no session is stored for, and a checkout another request
// holds, are answered with a code an agent can branch on: not_found and
// conflict. The missing one still says an order may exist; the busy one
// that this call did nothing.
func TestUCPCheckoutAnswersCarryACode(t *testing.T) {
	ctx := t.Context()
	stack := startUCPGateway(t)
	surface := surfacesByName(t, stack)["ucp"]

	t.Run("a checkout no session is stored for", func(t *testing.T) {
		id := uuid.NewString()
		for what, answer := range map[string]surfaceAnswer{
			"read":     surface.read(ctx, id),
			"update":   surface.update(ctx, id),
			"complete": surface.answer(ctx, id, uuid.NewString(), nil),
			"cancel":   surface.abandon(ctx, id),
		} {
			// The spec's error response, not a tool error.
			var gone ucp.ErrorResponse
			require.NoError(t, json.Unmarshal([]byte(answer.refusal), &gone),
				"not an error response: %s", answer.refusal)
			assert.Equal(t, "error", gone.UCP.Status, what)
			require.Len(t, gone.Messages, 1, what)
			m := gone.Messages[0]
			assert.Equal(t, mcptool.CodeNotFound, m.Code, what)
			assert.Equal(t, "unrecoverable", m.Severity, what)
			assert.Contains(t, m.Text, "an order may exist", what)
			assert.Contains(t, m.Text,
				"do not start another checkout before checking", what)
		}
	})

	t.Run("a checkout another request holds", func(t *testing.T) {
		id := surface.ready(t)
		before := stack.storedBytes(t, id)
		require.NoError(t, stack.rdb.Set(ctx, lockRedisKey(id),
			"another request", 10*time.Second).Err())
		t.Cleanup(func() {
			_ = stack.rdb.Del(ctx, lockRedisKey(id)).Err()
		})
		for what, answer := range map[string]surfaceAnswer{
			"update":   surface.update(ctx, id),
			"complete": surface.answer(ctx, id, uuid.NewString(), nil),
			"cancel":   surface.abandon(ctx, id),
		} {
			m := ucpRefusal(t, answer.refusal)
			assert.Equal(t, mcptool.CodeConflict, m.Code, what)
			assert.Contains(t, m.Text, "this call did nothing", what)
		}
		assert.Equal(t, before, stack.storedBytes(t, id))
		// A read takes no lock.
		assert.Equal(t, "ready_for_complete", surface.read(ctx, id).status)
	})

	t.Run("stock the store no longer has", func(t *testing.T) {
		id := surface.ready(t)
		stack.faults.stockShort.Store(true)
		t.Cleanup(func() { stack.faults.stockShort.Store(false) })
		m := ucpRefusal(t,
			surface.answer(ctx, id, uuid.NewString(), nil).refusal)
		assert.Equal(t, mcptool.CodeOutOfStock, m.Code)
		assert.Contains(t, m.Text, "not enough stock")
		assert.Contains(t, m.Text, "Ζυμαρικά")
	})

	t.Run("a checkout that placed its order", func(t *testing.T) {
		id := surface.ready(t)
		require.Equal(t, "completed",
			surface.complete(ctx, id, uuid.NewString(), nil))
		for what, answer := range map[string]surfaceAnswer{
			"update": surface.update(ctx, id),
			"cancel": surface.abandon(ctx, id),
		} {
			m := ucpRefusal(t, answer.refusal)
			assert.Equal(t, mcptool.CodeCheckoutClosed, m.Code, what)
			assert.Contains(t, m.Text, "already placed order", what)
		}
	})

	t.Run("a canceled checkout", func(t *testing.T) {
		id := surface.ready(t)
		require.Equal(t, "canceled", surface.abandon(ctx, id).status)
		for what, answer := range map[string]surfaceAnswer{
			"update":   surface.update(ctx, id),
			"complete": surface.answer(ctx, id, uuid.NewString(), nil),
		} {
			m := ucpRefusal(t, answer.refusal)
			assert.Equal(t, mcptool.CodeCheckoutClosed, m.Code, what)
			assert.Contains(t, m.Text, "is canceled and cannot be", what)
		}
	})
}
