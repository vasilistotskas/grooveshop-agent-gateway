//go:build integration

package integration

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/acp"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
)

// keyScripts gives act each script on an idempotency key from now on,
// numbered from 1: the claim first, then what settles it. An error act
// returns is the script's result, and it is not sent.
func (stack ucpStack) keyScripts(
	t *testing.T, key string, act func(n int32) error,
) {
	t.Helper()
	var seen atomic.Int32
	var ended atomic.Bool
	stack.rdb.AddHook(redisStep(func(cmd redis.Cmder) error {
		if ended.Load() || !savesKey(cmd, key) {
			return nil
		}
		return act(seen.Add(1))
	}))
	t.Cleanup(func() { ended.Store(true) })
}

// setFault turns a fault on until the test ends, and returns what turns it
// off sooner.
func setFault(t *testing.T, fault *atomic.Bool) func() {
	t.Helper()
	fault.Store(true)
	off := func() { fault.Store(false) }
	t.Cleanup(off)
	return off
}

// The answer of a call that found another one in its way.
var inTheWay = map[string]string{
	"acp": "409 idempotency_in_flight", "ucp": `"code":"conflict"`,
}

// TestIdempotency is the table of docs/idempotency.md: each subtest is
// named after its row's number, and holds it on both surfaces.
func TestIdempotency(t *testing.T) {
	stack := startUCPGateway(t)
	surfaces := surfacesByName(t, stack)
	base := stack.gw.URL + "/acp/checkout_sessions"
	p := newPlatform(t, stack)
	faults := stack.faults
	row := func(name string, body func(t *testing.T, s completionSurface)) {
		for _, s := range surfaces {
			t.Run(name+" over "+s.name, func(t *testing.T) { body(t, s) })
		}
	}
	keyState := func(t *testing.T, s completionSurface, id, key string) string {
		t.Helper()
		state, err := stack.rdb.Get(t.Context(), s.keyName(id, key)).Result()
		switch {
		case errors.Is(err, redis.Nil):
			return keyReleased
		case err == nil && strings.HasPrefix(state, "inflight:"):
			return keyInFlight
		}
		require.NoError(t, err)
		return keySpent
	}
	// completes sends the call again and requires that it runs, to the one
	// order of its checkout.
	completes := func(
		t *testing.T, s completionSurface, id, key string, placed int32,
	) {
		t.Helper()
		again := s.answer(t.Context(), id, key, nil)
		assert.Equal(t, "completed", again.status, again.refusal)
		assert.Equal(t, placed+1, faults.ordersPlaced.Load())
		assert.Equal(t, keySpent, keyState(t, s, id, key))
	}

	row("1 the order was placed", func(t *testing.T, s completionSurface) {
		id, key := s.ready(t), uuid.NewString()
		first := s.answer(t.Context(), id, key, nil)
		require.Equal(t, "completed", first.status, first.refusal)
		creates := faults.orderCreates.Load()

		assert.Equal(t, first, s.answer(t.Context(), id, key, nil))
		assert.Equal(t, creates, faults.orderCreates.Load())
	})

	for name, refusedFor := range map[string]struct {
		fault *atomic.Bool
		// stays: the store's change is there for the next attempt too,
		// which the checkout has shown by then.
		stays bool
	}{
		"the total changed":        {&faults.codFee, true},
		"the cart changed":         {&faults.lineSwapped, true},
		"the legal texts changed":  {&faults.termsEdited, true},
		"no stock":                 {&faults.stockShort, false},
		"an unpaid order":          {&faults.orderUnpaid, false},
		"a choice refused":         {&faults.codNotDelivered, false},
		"the store's own refusal":  {&faults.orderRefuse, false},
		"the store's own conflict": {&faults.orderConflict, false},
	} {
		row("2 and 3 "+name, func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			off := setFault(t, refusedFor.fault)
			first := s.answer(ctx, id, key, nil)
			require.NotEmpty(t, first.refusal)
			require.Equal(t, keySpent, keyState(t, s, id, key))
			if !refusedFor.stays {
				off()
			}
			creates := faults.orderCreates.Load()

			s.read(ctx, id)
			assert.Equal(t, first, s.answer(ctx, id, key, nil))
			assert.Equal(t, creates, faults.orderCreates.Load())

			completes(t, s, id, uuid.NewString(), placed)
		})
	}

	row("2 not ready", func(t *testing.T, s completionSurface) {
		ctx := t.Context()
		id, key := s.ready(t), uuid.NewString()
		stack.become(t, id, func(c *checkout.Session) {
			c.Buyer.Email = ""
			c.Recompute()
		})
		first := s.answer(ctx, id, key, nil)
		assert.Contains(t, first.refusal, "missing")
		stack.become(t, id, func(c *checkout.Session) {
			c.Buyer.Email = otherBuyerEmail
			c.Recompute()
		})
		assert.Equal(t, first, s.answer(ctx, id, key, nil))
	})

	row("4 the total changed and the answer was lost",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			creates := faults.orderCreates.Load()
			setFault(t, &faults.codFee)
			var scripts atomic.Int32
			stack.keyScripts(t, s.keyName(id, key), func(n int32) error {
				scripts.Store(n)
				return nil
			})
			first := s.answer(ctx, id, key, nil)
			// The claim, the answer; UCP's before and after it is shown.
			assert.EqualValues(t, map[string]int{"acp": 2, "ucp": 3}[s.name],
				scripts.Load(), "each answer is kept once")
			shown := fixtureShownTotal.Amount
			if s.name == "ucp" {
				shown += 450
			}
			assert.Equal(t, shown,
				stack.storedSession(t, id).Shown.Total.Amount)

			assert.Equal(t, first, s.answer(ctx, id, key, nil))
			assert.Equal(t, creates+1, faults.orderCreates.Load())
		})

	row("5 the refusal could not be recorded",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			before := stack.storedSession(t, id).Shown
			setFault(t, &faults.codFee)
			var down atomic.Bool
			down.Store(true)
			stack.keyScripts(t, s.keyName(id, key), func(n int32) error {
				if n > 1 && down.Load() {
					return errRedisDown
				}
				return nil
			})

			first := s.answer(ctx, id, key, nil)

			assert.Contains(t, first.refusal, "total_changed")
			assert.Empty(t, first.products, "no checkout is shown")
			assert.Equal(t, before, stack.storedSession(t, id).Shown)
			down.Store(false)
			assert.Contains(t, s.answer(ctx, id, key, nil).refusal,
				inTheWay[s.name])

			// Its claim over, the call runs at the total shown before.
			stack.lapse(t, s.keyName(id, key))
			assert.Contains(t, s.answer(ctx, id, key, nil).refusal,
				"total_changed")
			assert.Equal(t, placed, faults.ordersPlaced.Load())
		})

	// The refusal is recorded, and the checkout that takes its place is not:
	// what the key keeps names no total, and still runs nothing.
	t.Run("5 the shown checkout could not be recorded", func(t *testing.T) {
		ctx := t.Context()
		s := surfaces["ucp"]
		id, key := s.ready(t), uuid.NewString()
		setFault(t, &faults.codFee)
		stack.keyScripts(t, s.keyName(id, key), func(n int32) error {
			if n == 3 {
				return errRedisDown
			}
			return nil
		})
		first := s.answer(ctx, id, key, nil)
		assert.Contains(t, first.refusal, "total_changed")
		assert.Contains(t, first.refusal, "Read the checkout with get_checkout")
		assert.Empty(t, first.products, "the key does not hold the checkout")
		creates := faults.orderCreates.Load()

		assert.Equal(t, first, s.answer(ctx, id, key, nil))
		assert.Equal(t, creates, faults.orderCreates.Load())
	})

	for name, tc := range map[string]struct {
		fault *atomic.Bool
		want  map[string]string
	}{
		"6 an outage before the order": {&faults.quoteDown, map[string]string{
			"acp": "503 upstream_unavailable", "ucp": `"unavailable"`}},
		"7 a throttle": {&faults.orderThrottle, map[string]string{
			"acp": "429 ", "ucp": `"throttled"`}},
		"9 the store never confirmed the order": {&faults.orderCreate,
			map[string]string{"acp": "502 order_outcome_unknown",
				"ucp": "order_outcome_unknown"}},
		"11 the checkout could not be rendered": {&faults.orderRead,
			map[string]string{"acp": "503 ", "ucp": "order_placed"}},
	} {
		row(name, func(t *testing.T, s completionSurface) {
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			off := setFault(t, tc.fault)
			first := s.answer(t.Context(), id, key, nil)
			assert.Contains(t, first.refusal, tc.want[s.name])
			assert.Equal(t, keyReleased, keyState(t, s, id, key))
			off()

			completes(t, s, id, key, placed)
		})
	}

	row("8 another call holds the checkout",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			// The refusal frees the key, so it shows no total to order at.
			before := stack.storedSession(t, id).Shown
			off := setFault(t, &faults.codFee)
			require.NoError(t, stack.rdb.Set(ctx, lockRedisKey(id),
				"inflight:other", time.Minute).Err())
			first := s.answer(ctx, id, key, nil)
			assert.Contains(t, first.refusal, inTheWay[s.name])
			assert.Empty(t, first.products)
			assert.Equal(t, keyReleased, keyState(t, s, id, key))
			assert.Equal(t, before, stack.storedSession(t, id).Shown)
			off()
			stack.lapse(t, lockRedisKey(id))

			completes(t, s, id, key, placed)
		})

	row("8 another call changed the checkout",
		func(t *testing.T, s completionSurface) {
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			stack.storedMeanwhile(t, id)
			first := s.answer(t.Context(), id, key, nil)
			assert.Contains(t, first.refusal, inTheWay[s.name])
			assert.Equal(t, keyReleased, keyState(t, s, id, key))

			completes(t, s, id, key, placed)
		})

	row("9 the store's answers were lost",
		func(t *testing.T, s completionSurface) {
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			faults.orderAnswerLost.Store(1)
			lost := func(*http.Request) { faults.orderCreate.Store(true) }
			faults.orderHold.Store(&lost)
			t.Cleanup(func() {
				faults.orderHold.Store(nil)
				faults.orderCreate.Store(false)
			})
			first := s.answer(t.Context(), id, key, nil)
			assert.Contains(t, first.refusal, "order_outcome_unknown")
			faults.orderHold.Store(nil)
			faults.orderCreate.Store(false)
			assert.Equal(t, placed+1, faults.ordersPlaced.Load())

			completes(t, s, id, key, placed)
		})

	t.Run("10 the payment link failed", func(t *testing.T) {
		s := surfaces["ucp"]
		id, key := s.readyKeeping(t), uuid.NewString()
		placed := faults.ordersPlaced.Load()
		off := setFault(t, &faults.paymentLink)
		first := s.answer(t.Context(), id, key, nil)
		assert.Contains(t, first.refusal, "payment_link_failed")
		off()

		again := s.answer(t.Context(), id, key, nil)

		assert.Equal(t, "requires_escalation", again.status, again.refusal)
		assert.Equal(t, vivaCheckoutURL, again.continueURL)
		assert.Equal(t, placed+1, faults.ordersPlaced.Load())
		assert.Equal(t, again, s.answer(t.Context(), id, key, nil))
	})

	row("12 the checkout could not be saved",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			var down atomic.Bool
			down.Store(true)
			stack.rdb.AddHook(redisStep(func(cmd redis.Cmder) error {
				if down.Load() &&
					writesStatus(cmd, id, checkout.StatusCompleted) {
					return errRedisDown
				}
				return nil
			}))
			first := s.answer(ctx, id, key, nil)
			down.Store(false)
			assert.Contains(t, first.refusal, "order_placed")
			assert.NotContains(t, first.refusal+string(first.errorBody),
				"new key")

			assert.Equal(t, first, s.answer(ctx, id, key, nil))
			assert.Equal(t, placed+1, faults.ordersPlaced.Load())
			assert.Equal(t, keySpent, keyState(t, s, id, key))
		})

	for name, sameKey := range map[string]bool{
		"13 two at once with one key": true, "14 two at once with two": false,
	} {
		row(name, func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			second := key
			if !sameKey {
				second = uuid.NewString()
			}
			placed := faults.ordersPlaced.Load()
			held := stack.hold(t, "POST /api/v1/order", 1)[0]
			answered := make(chan surfaceAnswer, 1)
			go func() { answered <- s.answer(ctx, id, key, nil) }()
			await(t, held, "the first complete's order")

			loser := s.answer(ctx, id, second, nil)

			assert.Contains(t, loser.refusal, inTheWay[s.name])
			if !sameKey {
				assert.Equal(t, keyReleased, keyState(t, s, id, second))
			}
			held.open()
			first := <-answered
			require.Equal(t, "completed", first.status, first.refusal)
			if sameKey {
				assert.Equal(t, first, s.answer(ctx, id, key, nil))
			}
			completes(t, s, id, second, placed)
		})
	}

	for name, refused := range map[string]bool{
		"15 another payload after an order":  false,
		"15 another payload after a refusal": true,
	} {
		row(name, func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			if refused {
				off := setFault(t, &faults.stockShort)
				defer off()
			}
			first := s.answer(ctx, id, key, nil)
			before := stack.storedBytes(t, id)
			creates := faults.orderCreates.Load()

			if s.name == "acp" {
				assert.Equal(t, "422 idempotency_conflict",
					s.answer(ctx, id, key, otherBuyer()).refusal)
			} else {
				_, err := p.session.CallTool(ctx, &mcp.CallToolParams{
					Name: "complete_checkout", Arguments: map[string]any{
						"meta": p.meta(key), "id": id,
						"checkout": map[string]any{"payment": codPayment()},
					}})
				rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
				require.True(t, ok, "want a JSON-RPC error, got %v", err)
				assert.EqualValues(t, -32000, rpcErr.Code)
				var data map[string]string
				require.NoError(t, json.Unmarshal(rpcErr.Data, &data))
				assert.Equal(t, "idempotency_conflict", data["code"])
				assert.Contains(t, data["content"], "nothing was done")
			}

			assert.Equal(t, before, stack.storedBytes(t, id))
			assert.Equal(t, creates, faults.orderCreates.Load())
			assert.Equal(t, first, s.answer(ctx, id, key, nil))
		})
	}

	// The members in another order: the same call, whose refusal is given
	// again though its cause is gone.
	row("16 the same arguments written another way",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			send := func(buyerFirst bool) surfaceAnswer {
				members := []string{`"buyer":{"email":"` + otherBuyerEmail +
					`"}`, `"payment_data":{}`}
				if s.name == "ucp" {
					members = []string{`"id":"` + id + `"`,
						`"checkout":{"payment":{}}`}
				}
				if !buyerFirst {
					members[0], members[1] = members[1], members[0]
				}
				body := members[0] + ", " + members[1]
				if s.name == "acp" {
					req, err := http.NewRequestWithContext(ctx,
						http.MethodPost, base+"/"+id+"/complete",
						strings.NewReader("{"+body+"}"))
					require.NoError(t, err)
					req.Header.Set("Authorization", "Bearer "+acpBearerToken)
					req.Header.Set("API-Version", acp.Version)
					req.Header.Set("Idempotency-Key", key)
					a := acpSend(req)
					require.NoError(t, a.err)
					return surfaceAnswer{errorBody: a.body}
				}
				meta, err := json.Marshal(p.meta(key))
				require.NoError(t, err)
				res, err := p.session.CallTool(ctx, &mcp.CallToolParams{
					Name: "complete_checkout",
					Arguments: json.RawMessage(
						"{" + body + `, "meta":` + string(meta) + "}"),
				})
				require.NoError(t, err)
				return surfaceAnswer{refusal: refusedCall(t, res).Text}
			}
			off := setFault(t, &faults.stockShort)
			first := send(true)
			off()

			assert.Equal(t, first, send(false))
			assert.Equal(t, checkout.StatusReadyForComplete,
				stack.storedSession(t, id).Status)
		})

	// cancel cancels a checkout with a key of the test's choice.
	cancel := func(
		t *testing.T, s completionSurface, id, key string,
	) surfaceAnswer {
		t.Helper()
		if s.name == "acp" {
			return acpAnswer(t.Context(), base+"/"+id+"/cancel", key, nil)
		}
		return mcpAnswer(t.Context(), p.session, "cancel_checkout",
			map[string]any{"meta": p.meta(key), "id": id})
	}

	row("17 one key on two checkouts and two operations",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, other, key := s.ready(t), s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			off := setFault(t, &faults.stockShort)
			require.NotEmpty(t, s.answer(ctx, id, key, nil).refusal)
			off()

			completes(t, s, other, key, placed)
			assert.Equal(t, "canceled", cancel(t, s, id, key).status)
		})

	// On a gateway of its own: each platform's profile is fetched from the
	// caller's share of the discovery budget.
	t.Run("18 another platform's key", func(t *testing.T) {
		stack := startUCPGateway(t)
		owner, stranger := newSigningPlatform(t), newSigningPlatform(t)
		sessions := map[string]*mcp.ClientSession{
			"owner":    owner.connect(t, stack.gw.URL),
			"stranger": stranger.connect(t, stack.gw.URL),
			"unsigned": connectMCP(t, stack.gw.URL),
		}
		res := callTool(t, sessions["owner"], "create_checkout",
			map[string]any{
				"meta": owner.meta(""), "cart_id": stack.faults.carts.mint(),
				"checkout": map[string]any{
					"fulfillment": homeDelivery(), "payment": codPayment(),
				},
			})
		id := structured(t, res)["id"].(string)
		key := uuid.NewString()
		complete := func(caller string, meta map[string]any) *mcp.CallToolResult {
			return callTool(t, sessions[caller], "complete_checkout",
				map[string]any{"meta": meta, "id": id,
					"checkout": map[string]any{"payment": map[string]any{}}})
		}
		first := complete("owner", owner.meta(key))
		require.Equal(t, "missing", refusedCall(t, first).Code)

		checkoutGone(t, complete("stranger", stranger.meta(key)))
		checkoutGone(t, complete("unsigned", owner.meta(key)))
		assert.Equal(t, structured(t, first),
			structured(t, complete("owner", owner.meta(key))))

		// 17: a platform that signed is one client, and its key on another
		// checkout is another payload.
		_, err := sessions["owner"].CallTool(t.Context(), &mcp.CallToolParams{
			Name: "complete_checkout", Arguments: map[string]any{
				"meta": owner.meta(key), "id": uuid.NewString(),
				"checkout": map[string]any{"payment": map[string]any{}},
			}})
		rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
		require.True(t, ok, "want a JSON-RPC error, got %v", err)
		assert.EqualValues(t, -32000, rpcErr.Code)
	})

	row("19 the keys cannot be read", func(t *testing.T, s completionSurface) {
		id, key := s.ready(t), uuid.NewString()
		placed, creates := faults.ordersPlaced.Load(),
			faults.orderCreates.Load()
		stack.keyScripts(t, s.keyName(id, key), func(n int32) error {
			if n == 1 {
				return errRedisDown
			}
			return nil
		})
		before := stack.storedBytes(t, id)
		assert.Contains(t, s.answer(t.Context(), id, key, nil).refusal,
			"unavailable")
		assert.Equal(t, creates, faults.orderCreates.Load())
		assert.Equal(t, before, stack.storedBytes(t, id))

		completes(t, s, id, key, placed)
	})

	row("20 the gateway died holding the key",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id, key := s.ready(t), uuid.NewString()
			placed := faults.ordersPlaced.Load()
			require.NoError(t, stack.rdb.Set(ctx, s.keyName(id, key),
				"inflight:"+uuid.NewString(), time.Minute).Err())
			assert.Contains(t, s.answer(ctx, id, key, nil).refusal,
				inTheWay[s.name])
			assert.Equal(t, placed, faults.ordersPlaced.Load())
			stack.lapse(t, s.keyName(id, key))

			completes(t, s, id, key, placed)
		})

	row("21 no checkout is held", func(t *testing.T, s completionSurface) {
		id, key := uuid.NewString(), uuid.NewString()
		first := s.answer(t.Context(), id, key, nil)
		assert.Contains(t, first.refusal, "not_found")
		assert.Equal(t, first, s.answer(t.Context(), id, key, nil))
		kept := map[string]string{"acp": keySpent, "ucp": keyReleased}
		assert.Equal(t, kept[s.name], keyState(t, s, id, key))
	})

	row("22 and 23 a cancel", func(t *testing.T, s completionSurface) {
		id, key := s.ready(t), uuid.NewString()
		first := cancel(t, s, id, key)
		require.Equal(t, "canceled", first.status, first.refusal)
		before := stack.storedBytes(t, id)

		assert.Equal(t, first, cancel(t, s, id, key))
		assert.Equal(t, before, stack.storedBytes(t, id))
		repeat := cancel(t, s, id, uuid.NewString())
		if s.name == "acp" {
			assert.Contains(t, repeat.refusal, "405 ")
		} else {
			assert.Contains(t, repeat.refusal, "checkout_closed")
			assert.NotEmpty(t, repeat.products, "in the canceled checkout")
		}
	})

	// The cancel is stored, and the call finds itself in the checkout: it is
	// not told that its own cancel is not allowed.
	row("22 a cancel that could not be rendered",
		func(t *testing.T, s completionSurface) {
			id, key := s.ready(t), uuid.NewString()
			off := setFault(t, &faults.quoteDown)
			first := cancel(t, s, id, key)
			assert.Contains(t, first.refusal, "unavailable")
			assert.Equal(t, checkout.StatusCanceled,
				stack.storedSession(t, id).Status)
			off()

			assert.Equal(t, "canceled", cancel(t, s, id, key).status)
		})

	row("24 a day later", func(t *testing.T, s completionSurface) {
		ctx := t.Context()
		id, key := s.ready(t), uuid.NewString()
		placed := faults.ordersPlaced.Load()
		off := setFault(t, &faults.stockShort)
		require.NotEmpty(t, s.answer(ctx, id, key, nil).refusal)
		off()
		ttl, err := stack.rdb.TTL(ctx, s.keyName(id, key)).Result()
		require.NoError(t, err)
		assert.InDelta(t, (24 * time.Hour).Seconds(), ttl.Seconds(), 60)
		stack.lapse(t, s.keyName(id, key))

		completes(t, s, id, key, placed)
	})

	row("25 a new key after a lost answer",
		func(t *testing.T, s completionSurface) {
			ctx := t.Context()
			id := s.ready(t)
			placed := faults.ordersPlaced.Load()
			setFault(t, &faults.codFee)
			require.Contains(t, s.answer(ctx, id, uuid.NewString(), nil).refusal,
				"total_changed")

			next := s.answer(ctx, id, uuid.NewString(), nil)

			if s.name == "acp" {
				assert.Equal(t, "400 total_changed", next.refusal)
				assert.Equal(t, placed, faults.ordersPlaced.Load())
				return
			}
			assert.Equal(t, "completed", next.status, next.refusal)
			assert.Equal(t, map[string]any{
				"amount":   float64(fixtureShownTotal.Amount + 450),
				"currency": fixtureShownTotal.Currency,
			}, (*faults.lastOrder.Load())["expectedTotal"],
				"the total the lost answer showed")
		})

	t.Run("26 the order was paid since", func(t *testing.T) {
		ctx := t.Context()
		s := surfaces["ucp"]
		id, key := s.readyKeeping(t), uuid.NewString()
		first := s.answer(ctx, id, key, nil)
		require.Equal(t, "requires_escalation", first.status, first.refusal)
		require.Equal(t, http.StatusNoContent,
			stack.pushOrderEvent(t, "COMPLETED"))

		assert.Equal(t, first, s.answer(ctx, id, key, nil))
		assert.Equal(t, "completed", s.read(ctx, id).status)
	})

	t.Run("27 a checkout refused too often", func(t *testing.T) {
		ctx := t.Context()
		s := surfaces["ucp"]
		id, firstKey := s.ready(t), uuid.NewString()
		placed := faults.ordersPlaced.Load()
		off := setFault(t, &faults.stockShort)
		first := s.answer(ctx, id, firstKey, nil)
		for range 19 {
			require.Contains(t, s.answer(ctx, id, uuid.NewString(), nil).refusal,
				"out_of_stock")
		}
		before, key := stack.storedSession(t, id).Shown, uuid.NewString()
		setFault(t, &faults.codFee)

		refused := s.answer(ctx, id, key, nil)

		assert.Contains(t, refused.refusal, `"code":"throttled"`)
		assert.Contains(t, refused.refusal, "no order was placed")
		assert.Equal(t, keyReleased, keyState(t, s, id, key))
		assert.Equal(t, before, stack.storedSession(t, id).Shown)
		assert.Equal(t, first, s.answer(ctx, id, firstKey, nil),
			"no kept answer is dropped")
		off()
		faults.codFee.Store(false)
		completes(t, s, id, key, placed)
	})
}

// Rows 28 and 29: what a caller's keys keep takes the room of its checkouts. A
// refusal there is no room for is throttled and shows nothing; an order waits
// for none, and its answer takes none.
func TestIdempotencyWithoutRoom(t *testing.T) {
	ctx := t.Context()
	stack := startUCPGatewayWith(t,
		func(h http.Handler) http.Handler { return h }, 60_000)
	s := surfacesByName(t, stack)["ucp"]
	const account = "ag:room:guests:127.0.0.1"
	id := s.ready(t)
	open := ledger(t, stack.rdb, account)
	off := setFault(t, &stack.faults.stockShort)
	kept := 0
	var key string
	for {
		key = uuid.NewString()
		a := s.answer(ctx, id, key, nil)
		if strings.Contains(a.refusal, `"code":"throttled"`) {
			break
		}
		require.Contains(t, a.refusal, "out_of_stock")
		raw, err := stack.rdb.Get(ctx, s.keyName(id, key)).Result()
		require.NoError(t, err)
		open += int64(len(raw)) + 384
		assert.Equal(t, open, ledger(t, stack.rdb, account))
		kept++
		require.Less(t, kept, 10, "the room was never full")
	}
	require.NotZero(t, kept)
	n, err := stack.rdb.Exists(ctx, s.keyName(id, key)).Result()
	require.NoError(t, err)
	assert.Zero(t, n, "its key is free")
	off()

	placed := s.answer(ctx, id, key, nil)

	assert.Equal(t, "completed", placed.status, placed.refusal)
	assert.Equal(t, placed, s.answer(ctx, id, key, nil))
	assert.Less(t, ledger(t, stack.rdb, account), open,
		"the order gave its checkout's room back, and took none")
}
