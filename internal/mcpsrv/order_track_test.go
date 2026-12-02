package mcpsrv

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// orderCall is one call the fake Django saw.
type orderCall struct {
	path  string
	token string
	body  map[string]any
}

// orderHandlers serves both ways an order is opened from their fixtures,
// or status with a refusal, and records each call.
func orderHandlers(t *testing.T, status int) (*handlers, *[]orderCall) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "..", "testdata",
			"fixtures", "django", name))
		require.NoError(t, err)
		return b
	}
	byNumber, byUUID := read("order_lookup.json"), read("order_by_uuid.json")
	var seen []orderCall
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			call := orderCall{
				path: r.URL.Path, token: r.Header.Get("X-Cart-Token"),
			}
			if r.Method == http.MethodPost {
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&call.body))
			}
			seen = append(seen, call)
			w.Header().Set("Content-Type", "application/json")
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "30")
			}
			w.WriteHeader(status)
			switch {
			case status == http.StatusTooManyRequests:
				_, _ = w.Write([]byte(
					`{"detail":"Request was throttled.","code":"throttled"}`))
			case status != http.StatusOK:
				_, _ = w.Write([]byte(
					`{"detail":"No order.","code":"order_not_found"}`))
			case r.URL.Path == "/api/v1/order/lookup":
				_, _ = w.Write(byNumber)
			default:
				_, _ = w.Write(byUUID)
			}
		}))
	t.Cleanup(srv.Close)
	log := slog.New(slog.DiscardHandler)
	return &handlers{deps: Deps{Site: testSite, Django: django.New(
		srv.URL+"/api/v1", "api.example.test", "secret", 5*time.Second,
		log, nil)}}, &seen
}

// A shopper knows their order's number, not its uuid: the number with
// the email it was placed with opens it.
func TestTrackOrderByNumberAndEmail(t *testing.T) {
	h, seen := orderHandlers(t, http.StatusOK)
	ctx := tenant.NewContext(t.Context(), cartTenant())

	res, out, err := h.trackOrder(ctx, nil, TrackOrderIn{
		OrderNumber: 684, Email: " guest@example.com ",
	})

	require.NoError(t, err)
	assert.Equal(t, int64(684), out.OrderNumber)
	assert.Equal(t, "PROCESSING", out.Status)
	require.Len(t, out.Items, 1)
	assert.Equal(t, "PST-369773", out.Items[0].SKU)
	require.NotNil(t, out.Tracking)
	assert.Equal(t, "acs", out.Tracking.Carrier)
	assert.Contains(t, resultText(res), "Order #684")
	require.Len(t, *seen, 1)
	assert.Equal(t, "/api/v1/order/lookup", (*seen)[0].path)
	assert.Equal(t, "guest@example.com", (*seen)[0].body["email"])
	assert.Empty(t, (*seen)[0].token)
}

// A signed-in chat shopper's own orders open by number alone: the cart
// token is their proof, sent instead of an email.
func TestTrackOrderByNumberWhenSignedIn(t *testing.T) {
	h, seen := orderHandlers(t, http.StatusOK)

	_, out, err := h.trackOrder(signedIn(t), nil,
		TrackOrderIn{OrderNumber: 684})

	require.NoError(t, err)
	assert.Equal(t, int64(684), out.OrderNumber)
	require.Len(t, *seen, 1)
	assert.NotEmpty(t, (*seen)[0].token)
	assert.NotContains(t, (*seen)[0].body, "email")
}

// An order opened by its uuid answers the same shape, with its number.
func TestTrackOrderByUUID(t *testing.T) {
	h, seen := orderHandlers(t, http.StatusOK)
	ctx := tenant.NewContext(t.Context(), cartTenant())

	_, out, err := h.trackOrder(ctx, nil, TrackOrderIn{
		OrderUUID: "b9be45e5-6062-4976-ae7b-2c31eb2ad689",
	})

	require.NoError(t, err)
	assert.Equal(t, int64(684), out.OrderNumber)
	require.Len(t, *seen, 1)
	assert.Equal(t,
		"/api/v1/order/uuid/b9be45e5-6062-4976-ae7b-2c31eb2ad689",
		(*seen)[0].path)
}

// Arguments that name no order, or two ways at once, or a number a guest
// gives without its email, are refused before the store is asked.
func TestTrackOrderRefusesArgumentsThatOpenNothing(t *testing.T) {
	h, seen := orderHandlers(t, http.StatusOK)
	ctx := tenant.NewContext(t.Context(), cartTenant())

	for name, in := range map[string]TrackOrderIn{
		"nothing":     {},
		"both":        {OrderNumber: 684, OrderUUID: "x", Email: "a@b.c"},
		"no email":    {OrderNumber: 684},
		"blank email": {OrderNumber: 684, Email: "  "},
		"negative":    {OrderNumber: -1, Email: "a@b.c"},
	} {
		_, _, err := h.trackOrder(ctx, nil, in)
		var te *mcptool.ToolError
		require.ErrorAs(t, err, &te, name)
		assert.Equal(t, mcptool.CodeInvalid, te.Code, name)
	}
	assert.Empty(t, *seen)
}

// A number and email that open nothing say so in the same words whatever
// was wrong, and send the shopper to the order's emails.
func TestTrackOrderByNumberThatOpensNothing(t *testing.T) {
	h, _ := orderHandlers(t, http.StatusNotFound)
	ctx := tenant.NewContext(t.Context(), cartTenant())

	_, _, err := h.trackOrder(ctx, nil, TrackOrderIn{
		OrderNumber: 684, Email: "other@example.com",
	})

	var te *mcptool.ToolError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, mcptool.CodeNotFound, te.Code)
	assert.Contains(t, te.Hint, "that number and email")
}

// A signed-in shopper whose number opens none of their orders is pointed at
// the order's emails, never asked to sign in or for an email.
func TestTrackOrderByOwnNumberThatOpensNothing(t *testing.T) {
	h, _ := orderHandlers(t, http.StatusNotFound)

	_, _, err := h.trackOrder(signedIn(t), nil, TrackOrderIn{OrderNumber: 684})

	var te *mcptool.ToolError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, mcptool.CodeNotFound, te.Code)
	assert.Contains(t, te.Hint, "the shopper's own orders")
	assert.NotContains(t, te.Hint, "sign in")
}

// A cart token Django refuses on the lookup is the shopper's session gone:
// cart_unreachable, as on the cart routes, never "no such order".
func TestTrackOrderWithARefusedToken(t *testing.T) {
	h, _ := orderHandlers(t, http.StatusUnauthorized)

	_, _, err := h.trackOrder(signedIn(t), nil, TrackOrderIn{OrderNumber: 684})

	var te *mcptool.ToolError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, mcptool.CodeCartUnreachable, te.Code)
}

// Django's per-visitor lookup budget, spent, is throttled with its wait.
func TestTrackOrderByNumberThrottled(t *testing.T) {
	h, _ := orderHandlers(t, http.StatusTooManyRequests)
	ctx := tenant.NewContext(t.Context(), cartTenant())

	_, _, err := h.trackOrder(ctx, nil, TrackOrderIn{
		OrderNumber: 684, Email: "guest@example.com",
	})

	var te *mcptool.ToolError
	require.ErrorAs(t, err, &te)
	assert.Equal(t, mcptool.CodeThrottled, te.Code)
	assert.Equal(t, 30, te.RetryAfter)
}
