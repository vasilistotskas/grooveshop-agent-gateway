package mcpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/httpmw"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// keptAnswer is what a complete's or a cancel's key keeps
// (checkout.HeldKey.Keep): the result as the call was given it.
type keptAnswer struct {
	Result json.RawMessage `json:"result"`
	// Text is the result's text content; empty for one without its own,
	// which the SDK gives the result's JSON.
	Text string `json:"text,omitempty"`
	// RefusedAs is CheckoutResult.refusedAs, so a replay is logged and
	// counted as its first answer was.
	RefusedAs string `json:"refusedAs,omitempty"`
}

// errKeyReused answers a key that was answered for another payload
// (overview, "Idempotency key reused with different payload": -32000). It
// is no refusal of the checkout: nothing was read for it.
func errKeyReused() error {
	data, _ := json.Marshal(map[string]string{
		"code": "idempotency_conflict",
		"content": "meta.idempotency-key was already used for a call with " +
			"other arguments, so nothing was done. Send this call with a " +
			"new key.",
	})
	return &jsonrpc.Error{
		Code: -32000, Message: "Idempotency key reused", Data: data,
	}
}

// takeKey takes the call's idempotency key before its checkout is read
// (docs/idempotency.md). It returns nil when the call holds the key
// (call.key) and runs, else the call's answer: what the key keeps for the
// same call; for one still running, busy's.
func (h *handlers) takeKey(
	ctx context.Context, c *call, busy toolResult,
) toolResult {
	fingerprint, err := checkout.Fingerprint(c.req.Params.Arguments)
	if err != nil {
		return refusedBy(invalidInput("the arguments are not JSON")).answer
	}
	c.keyed = checkout.KeyedCall{
		Schema: c.t.SchemaName, Caller: ucpCaller(ctx),
		Operation: c.op.keyed, Session: c.id,
		Key: c.meta.IdempotencyKey, Fingerprint: fingerprint,
	}
	c.mark = c.keyed.Mark()
	taken, err := h.deps.Checkout.TakeKey(ctx, c.keyed)
	var kept keptAnswer
	if err == nil && taken.State == checkout.KeyAnswered {
		err = json.Unmarshal(taken.Answer, &kept)
	}
	if err != nil {
		return refusedBy(errCheckoutUnavailable).answer
	}
	switch taken.State {
	case checkout.KeyTaken:
		c.key = taken.Held
		return nil
	case checkout.KeyReused:
		return refusedBy(errKeyReused()).answer
	case checkout.KeyAnswered:
		return func() (*mcp.CallToolResult, CheckoutResult, error) {
			var res *mcp.CallToolResult
			if kept.Text != "" {
				res = textResult("%s", kept.Text)
			}
			return res, CheckoutResult{
				kept: kept.Result, refusedAs: kept.RefusedAs,
			}, nil
		}
	case checkout.KeyBusy:
	}
	return busy
}

// settleKey keeps the call's answer against its key, or frees the key for one
// that asks for the same call again (CheckoutResult.again), is a protocol
// error, or that there is no room to keep. The last is no refusal to place an
// order (refusedToPlace keeps those itself): run again, the call finds the
// checkout as it left it. The answer stands whatever becomes of the key: it
// says what the call did.
func (h *handlers) settleKey(
	ctx context.Context, c *call, res *mcp.CallToolResult,
	out CheckoutResult, err error,
) {
	if c.settled {
		return
	}
	if err == nil && !out.again {
		err := h.keep(ctx, c, res, out)
		if !errors.Is(err, checkout.ErrNotKept) {
			return
		}
	}
	if err := c.key.Free(ctx); err != nil {
		h.logUnsettled(ctx, c, err)
	}
}

// keep keeps an answer against the call's key, in its caller's room among the
// answers unless the call placed an order. One that changed nothing is one of
// the few such a checkout's keys keep.
func (h *handlers) keep(
	ctx context.Context, c *call, res *mcp.CallToolResult, out CheckoutResult,
) error {
	switch {
	case c.placed:
		return h.keepBy(ctx, c, res, out, c.key.Keep, room.Account{})
	case c.canceled:
		return h.keepBy(ctx, c, res, out, c.key.Keep, answersOf(ctx))
	}
	return h.keepBy(ctx, c, res, out, c.key.KeepUnchanged, answersOf(ctx))
}

// answersOf is whose room the answers kept for ctx's caller take.
func answersOf(ctx context.Context) room.Account {
	return room.Account{Pool: room.Answers, Caller: httpmw.ClientFrom(ctx)}
}

// keepBy keeps an answer by one of the key's ways to (checkout.HeldKey).
func (h *handlers) keepBy(
	ctx context.Context, c *call, res *mcp.CallToolResult, out CheckoutResult,
	by func(context.Context, any, room.Account) error, account room.Account,
) error {
	result, err := text.JSON(out)
	if err != nil {
		return err
	}
	answer := keptAnswer{Result: result, RefusedAs: out.refusedAs}
	if res != nil && len(res.Content) > 0 {
		if said, ok := res.Content[0].(*mcp.TextContent); ok {
			answer.Text = said.Text
		}
	}
	err = by(ctx, answer, account)
	if err != nil && !errors.Is(err, checkout.ErrNotKept) {
		h.logUnsettled(ctx, c, err)
	}
	return err
}

// logUnsettled reports a key left as its claim wrote it, in flight until
// the claim lapses, or one that became another call's.
func (h *handlers) logUnsettled(ctx context.Context, c *call, err error) {
	h.deps.Log.ErrorContext(ctx, "ucp: idempotency key not settled",
		slog.Any("call", c.keyed), slog.String("error", err.Error()))
}
