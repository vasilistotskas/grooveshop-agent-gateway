//go:build integration

package integration

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// What the gateway keeps in Redis is spelled as it was sent, never escaped for
// an HTML page: the checkouts, an order's link, the answers both surfaces' keys keep.
func TestWhatRedisHoldsIsSpelledAsItWasSent(t *testing.T) {
	stack := startUCPGateway(t)
	sink := httptest.NewServer(newWebhookSink().handler())
	t.Cleanup(sink.Close)
	p := platform{session: connectMCP(t, stack.gw.URL),
		profile: servePlatformProfile(t,
			sink.URL+"/ucp/orders?store=a&key=b", nil)}
	buyer := map[string]any{
		"first_name": "Α&Β", "last_name": "<Γ>",
		"email": "maria@example.test", "phone_number": "+306912345678",
	}
	cod := map[string]any{"instruments": []any{map[string]any{
		"handler_id": ucp.HandlerID,
		"type":       ucp.InstrumentCashOnDelivery, "selected": true,
	}}}

	res := callTool(t, p.session, "create_checkout", map[string]any{
		"meta": p.meta(""), "cart_id": fixtureCartID,
		"checkout": map[string]any{
			"buyer": buyer, "fulfillment": homeDelivery(), "payment": cod,
		},
	})
	require.False(t, res.IsError, "%v", res.Content)
	id := structured(t, res)["id"]
	res = callTool(t, p.session, "complete_checkout", map[string]any{
		"meta": p.meta(uuid.NewString()), "id": id,
		"checkout": map[string]any{"payment": cod},
	})
	require.Equal(t, "completed", structured(t, res)["status"])
	resp, body := acpCall(t, http.MethodPost,
		stack.gw.URL+"/acp/checkout_sessions", map[string]any{
			"line_items": []map[string]any{{"id": "1"}}, "currency": "EUR",
			"capabilities": map[string]any{}, "buyer": buyer,
		}, uuid.NewString())
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)

	spelled := map[string]bool{}
	keys, err := stack.rdb.Keys(t.Context(), "*").Result()
	require.NoError(t, err)
	for _, key := range keys {
		kind, err := stack.rdb.Type(t.Context(), key).Result()
		require.NoError(t, err)
		if kind != "string" {
			continue
		}
		raw, err := stack.rdb.Get(t.Context(), key).Result()
		require.NoError(t, err)
		assert.NotContains(t, raw, `\u00`, key)
		for _, family := range []string{
			":orderlink:", ":cs:", ":idem:v4:acp:", ":idem:v4:ucp:"} {
			if strings.Contains(key, family) && strings.Contains(raw, "&") {
				spelled[family] = true
			}
		}
	}
	assert.Equal(t, map[string]bool{
		":orderlink:": true, ":cs:": true,
		":idem:v4:acp:": true, ":idem:v4:ucp:": true,
	}, spelled)
}
