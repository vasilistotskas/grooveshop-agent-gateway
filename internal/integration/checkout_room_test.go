//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/room"
)

// smallRoom is a room a test can fill.
const smallRoom = 1 << 20

// ledger is what an account's key says its checkouts hold.
func ledger(t *testing.T, rdb *redis.Client, key string) int64 {
	t.Helper()
	slots, err := rdb.HGetAll(t.Context(), key).Result()
	require.NoError(t, err)
	var held int64
	for _, bytes := range slots {
		var n int64
		_, err := fmt.Sscan(bytes, &n)
		require.NoError(t, err)
		assert.Positive(t, n, "a slot nothing ends in is removed")
		held += n
	}
	return held
}

// guestSession is a session on a cart of its own, of a guest at address.
func guestSession(schema, address string) *checkout.Session {
	s := checkout.NewSession(schema, "shop.test", checkout.ProtocolUCP,
		uuid.NewString())
	s.Account = room.Account{
		Pool: room.Guests, Caller: address,
	}
	return s
}

// Whatever becomes of its checkouts (stored, changed, canceled, discarded,
// ordered), an account's ledger holds exactly what the stored ones without an
// order take, and what is counted is near what Redis uses for them.
func TestAnAccountHoldsWhatItsCheckoutsTake(t *testing.T) {
	ctx := t.Context()
	store, rdb := startStore(t)
	const address = "203.0.113.7"
	keys := []string{"ag:room:guests:" + address,
		"ag:demostore:room:guests", "ag:room:guests"}
	random := rand.New(rand.NewPCG(1, 2))
	var open []*checkout.Session
	for range 400 {
		if len(open) < 3 || random.IntN(3) == 0 {
			s := guestSession("demostore", address)
			require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))
			open = append(open, s)
			continue
		}
		i := random.IntN(len(open))
		s := open[i]
		switch random.IntN(6) {
		case 0:
			require.NoError(t, store.Discard(ctx, s))
			open = append(open[:i], open[i+1:]...)
		case 1:
			s.OrderUUID = uuid.NewString()
			s.Status = checkout.StatusCompleted
			require.NoError(t, store.Save(ctx, s))
			assert.Zero(t, s.Account)
			open = append(open[:i], open[i+1:]...)
		case 2:
			s.Status = checkout.StatusCanceled
			require.NoError(t, store.Save(ctx, s))
			open = append(open[:i], open[i+1:]...)
		default:
			s.Buyer.FirstName = strings.Repeat("Μ", random.IntN(150))
			require.NoError(t, store.SaveSubmitted(ctx, s))
		}
	}

	var counted, used int64
	stored, err := rdb.Keys(ctx, sessionRedisKey("*")).Result()
	require.NoError(t, err)
	for _, key := range stored {
		raw, err := rdb.Get(ctx, key).Result()
		require.NoError(t, err)
		var s checkout.Session
		require.NoError(t, json.Unmarshal([]byte(raw), &s))
		if s.OrderUUID != "" {
			continue
		}
		counted += int64(len(raw)) + 384
		for _, k := range []string{key,
			"ag:demostore:checkoutcart:" + s.CartID} {
			n, err := rdb.MemoryUsage(ctx, k).Result()
			require.NoError(t, err)
			used += n
		}
	}
	require.NotZero(t, counted)
	for _, key := range keys {
		assert.Equal(t, counted, ledger(t, rdb, key), key)
		ttl, err := rdb.TTL(ctx, key).Result()
		require.NoError(t, err)
		assert.InDelta(t, (30 * time.Minute).Seconds(), ttl.Seconds(), 360,
			"kept while its last checkout is")
	}
	assert.InEpsilon(t, counted, used, 0.15)
}

// A caller, a store and a kind of caller each have their share, and a
// checkout past one is refused with the time it comes back in. What is stored
// already is never held up by it: a save that submits nothing, a cancel, and
// an order, which gives its room back.
func TestNoAccountHoldsMoreThanItsShare(t *testing.T) {
	ctx := t.Context()
	rdb := startRedis(t)
	store := checkout.NewStore(rdb, storeTimeout,
		room.New(rdb, smallRoom, nil))
	// fill stores checkouts of a guest until one is refused.
	fill := func(t *testing.T, schema, address string) []*checkout.Session {
		t.Helper()
		var stored []*checkout.Session
		for range 200 {
			s := guestSession(schema, address)
			s.Buyer.FirstName = strings.Repeat("Μ", 150)
			err := store.Create(ctx, s, checkout.CartHolder{})
			if err == nil {
				stored = append(stored, s)
				continue
			}
			var full *room.FullError
			require.ErrorAs(t, err, &full)
			assert.Greater(t, full.RetryAfter, 29*time.Minute)
			assert.LessOrEqual(t, full.RetryAfter, 35*time.Minute)
			require.ErrorAs(t, store.Room(ctx, s), &full)
			n, err := rdb.Exists(ctx, sessionRedisKey(s.ID)).Result()
			require.NoError(t, err)
			assert.Zero(t, n, "nothing is written")
			return stored
		}
		t.Fatal("no share was ever full")
		return nil
	}

	first := fill(t, "demostore", "203.0.113.1")
	assert.LessOrEqual(t, ledger(t, rdb, "ag:room:guests:203.0.113.1"),
		int64(smallRoom/6))

	last := first[0]
	last.Buyer.FirstName = strings.Repeat("Μ", 5000)
	var full *room.FullError
	require.ErrorAs(t, store.SaveSubmitted(ctx, last), &full)
	require.NoError(t, store.Save(ctx, last),
		"the gateway's own saves are never held up")
	last.OrderUUID, last.Status = uuid.NewString(), checkout.StatusCompleted
	require.NoError(t, store.Save(ctx, last))
	require.NoError(t, store.Create(ctx,
		guestSession("demostore", "203.0.113.1"), checkout.CartHolder{}),
		"an order gives its room back")

	// Other callers fill the store, then the pool over other stores.
	for i := 2; ledger(t, rdb, "ag:demostore:room:guests") <
		smallRoom/2-4<<10; i++ {
		fill(t, "demostore", fmt.Sprintf("203.0.113.%d", i))
	}
	for i := range 40 {
		s := guestSession(fmt.Sprintf("store%d", i),
			fmt.Sprintf("198.51.100.%d", i))
		if store.Room(ctx, s) == nil {
			fill(t, s.Schema, s.Account.Caller)
		}
	}
	assert.LessOrEqual(t, ledger(t, rdb, "ag:demostore:room:guests"),
		int64(smallRoom/2))
	assert.LessOrEqual(t, ledger(t, rdb, "ag:room:guests"), int64(smallRoom))
	late := guestSession("acme", "192.0.2.1")
	late.Buyer.FirstName = strings.Repeat("Μ", 5000)
	require.ErrorAs(t, store.Room(ctx, late), &full)

	customer := guestSession("demostore", "192.0.2.1")
	customer.Account.Pool = room.Customers
	require.NoError(t, store.Create(ctx, customer, checkout.CartHolder{}),
		"a customer's room is their own")
	platform := newSession()
	require.NoError(t, store.Create(ctx, platform, checkout.CartHolder{}),
		"the store's own platform takes none")
}

// A canceled checkout takes room no longer than an open one: with every one
// canceled, there is room again as soon as if none were.
func TestACanceledCheckoutTakesRoomNoLongerThanAnOpenOne(t *testing.T) {
	ctx := t.Context()
	rdb := startRedis(t)
	store := checkout.NewStore(rdb, storeTimeout,
		room.New(rdb, smallRoom, nil))
	next := func() *checkout.Session {
		s := guestSession("demostore", "203.0.113.1")
		s.Buyer.FirstName = strings.Repeat("Μ", 150)
		return s
	}
	var open []*checkout.Session
	var full *room.FullError
	for {
		s := next()
		err := store.Create(ctx, s, checkout.CartHolder{})
		if err != nil {
			require.ErrorAs(t, err, &full)
			break
		}
		open = append(open, s)
		require.Less(t, len(open), 200, "no share was ever full")
	}

	for _, s := range open {
		s.Status = checkout.StatusCanceled
		require.NoError(t, store.Save(ctx, s))
	}

	require.ErrorAs(t, store.Room(ctx, next()), &full)
	assert.LessOrEqual(t, full.RetryAfter, 35*time.Minute)
	ttl, err := rdb.TTL(ctx, "ag:room:guests").Result()
	require.NoError(t, err)
	assert.LessOrEqual(t, ttl, 35*time.Minute, "all of it is back by then")
}

// What ended is counted no more, without any call having removed it.
func TestRoomComesBackWhenCheckoutsEnd(t *testing.T) {
	ctx := t.Context()
	rdb := startRedis(t)
	store := checkout.NewStore(rdb, storeTimeout,
		room.New(rdb, smallRoom, nil))
	s := guestSession("demostore", "203.0.113.1")
	slot := time.Now().Add(-time.Minute).UnixMilli() / (5 * 60 * 1000)
	for _, key := range []string{"ag:room:guests:203.0.113.1",
		"ag:demostore:room:guests", "ag:room:guests"} {
		require.NoError(t, rdb.HSet(ctx, key, slot, smallRoom).Err())
	}

	require.NoError(t, store.Create(ctx, s, checkout.CartHolder{}))

	n, err := rdb.HExists(ctx, "ag:room:guests",
		strconv.FormatInt(slot, 10)).Result()
	require.NoError(t, err)
	assert.False(t, n)
}

// from is an HTTP transport whose requests come from an address, as Traefik
// passes it on, with a customer's bearer when there is one.
type from struct{ address, bearer string }

func (f from) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Forwarded-For", f.address+", 172.71.0.1")
	if f.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+f.bearer)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (f from) connect(t *testing.T, gatewayURL string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{
		Name: "e2e-room-client", Version: "test",
	}, nil)
	session, err := client.Connect(t.Context(),
		&mcp.StreamableClientTransport{
			Endpoint:             gatewayURL + "/mcp",
			HTTPClient:           &http.Client{Transport: f},
			DisableStandaloneSSE: true,
		}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// longestSubmission is a checkout with every text as long as the store takes
// it, so far as a create takes them together.
func longestSubmission() map[string]any {
	long := func(n int) string { return strings.Repeat("ώ", n) }
	return map[string]any{
		"buyer": map[string]any{
			"first_name": long(150), "last_name": long(150),
			"email": long(255), "phone_number": long(128),
		},
		"fulfillment": map[string]any{"methods": []any{map[string]any{
			"type": "shipping", "line_item_ids": []any{},
			"destinations": []any{map[string]any{
				"street_address": long(255), "extended_address": long(255),
				"address_locality": long(100), "postal_code": long(20),
				"address_country": "GR",
			}},
		}}},
	}
}

// What guests leave behind has a limit on every pod together, so the store's
// Redis keeps room for the rest however many checkouts guests start: a
// checkout already open is completed, and customers and the store's own
// platform check out.
func TestWhatGuestsLeaveHasALimit(t *testing.T) {
	ctx := t.Context()
	stack := startUCPGatewayWith(t,
		func(h http.Handler) http.Handler { return h }, smallRoom)
	const maxMemory = 4 << 20
	require.NoError(t, stack.rdb.ConfigSet(ctx, "maxmemory-policy",
		"noeviction").Err())
	require.NoError(t, stack.rdb.ConfigSet(ctx, "maxmemory",
		strconv.Itoa(maxMemory)).Err())
	p := newPlatform(t, stack)
	surfaces := surfacesByName(t, stack)
	earlier := surfaces["ucp"].ready(t)

	create := func(
		ctx context.Context, session *mcp.ClientSession,
	) surfaceAnswer {
		return mcpAnswer(ctx, session, "create_checkout", map[string]any{
			"meta": p.meta(""), "cart_id": stack.faults.carts.mint(),
			"checkout": longestSubmission(),
		})
	}
	created, refused := 0, 0
	for i := range 30 {
		guest := from{address: fmt.Sprintf("198.51.100.%d", i+1)}.
			connect(t, stack.gw.URL)
		for {
			carts := stack.faults.cartCreates.Load()
			a := create(ctx, guest)
			if a.status != "" {
				created++
				require.Less(t, created, 500, "no share was ever full")
				continue
			}
			require.Contains(t, a.refusal, `"code":"throttled"`)
			assert.Contains(t, a.refusal, `"retryAfterSeconds":`)
			assert.Contains(t, a.refusal, "wait retryAfterSeconds, then "+
				"send the call again. Canceling other checkouts does not help")
			assert.NotContains(t, strings.ToLower(a.refusal), "completing",
				"no reason to place an order")
			assert.Contains(t, a.refusal, "No checkout was created")
			assert.Equal(t, carts, stack.faults.cartCreates.Load())
			refused++
			break
		}
	}
	assert.Equal(t, 30, refused)
	assert.LessOrEqual(t, ledger(t, stack.rdb, "ag:room:guests"),
		int64(smallRoom))

	metrics, err := http.Get(stack.gw.URL + "/metrics")
	require.NoError(t, err)
	scraped, err := io.ReadAll(metrics.Body)
	require.NoError(t, err)
	require.NoError(t, metrics.Body.Close())
	assert.Contains(t, string(scraped),
		`gateway_room_refusals_total{pool="guests"} 30`)

	info, err := stack.rdb.InfoMap(ctx, "memory").Result()
	require.NoError(t, err)
	var used int64
	_, err = fmt.Sscan(info["Memory"]["used_memory"], &used)
	require.NoError(t, err)
	assert.Less(t, used, int64(maxMemory*3/4))

	assert.Equal(t, "completed",
		surfaces["ucp"].complete(ctx, earlier, uuid.NewString(), nil))
	assert.Equal(t, "completed", surfaces["acp"].complete(ctx,
		surfaces["acp"].ready(t), uuid.NewString(), nil))
	customer := from{address: "198.51.100.1", bearer: "linked-token"}.
		connect(t, stack.gw.URL)
	a := create(ctx, customer)
	assert.Equal(t, "incomplete", a.status, a.refusal)
}
