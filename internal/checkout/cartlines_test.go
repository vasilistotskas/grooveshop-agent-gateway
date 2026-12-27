package checkout

import (
	"encoding/json"
	"fmt"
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
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

const syncedCartID = "29eb4495-e018-45e7-b59c-6646302bd4ef"

// listDjango is a Django that holds a cart to limit different products. It
// records each call and the body of the last, and answers with the cart.
func listDjango(t *testing.T, limit int) (
	dj *django.Client, calls *[]string, body *map[string]any,
) {
	t.Helper()
	cart, err := os.ReadFile(filepath.Join("..", "..", "testdata",
		"fixtures", "django", "cart_with_items.json"))
	require.NoError(t, err)
	calls, body = new([]string), new(map[string]any)
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			*calls = append(*calls, r.Method+" "+r.URL.Path)
			*body = nil
			assert.NoError(t, json.NewDecoder(r.Body).Decode(body))
			w.Header().Set("Content-Type", "application/json")
			if items, _ := (*body)["items"].([]any); len(items) > limit {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"code": "cart_line_limit", `+
					`"detail": "Full.", "limit": %d}`, limit)
				return
			}
			_, _ = w.Write(cart)
		}))
	t.Cleanup(srv.Close)
	return django.New(srv.URL+"/api/v1", "api.example.test", "secret",
		5*time.Second, slog.New(slog.DiscardHandler),
		obs.NewMetrics()), calls, body
}

// The lines a UCP or ACP checkout sets book the cart as the agent's, the
// same source its order gets, so the admin reads "AI agent" on both.
func TestSyncCartLinesBooksTheCartAsTheAgents(t *testing.T) {
	dj, _, body := listDjango(t, 100)
	for _, protocol := range []string{ProtocolUCP, ProtocolACP} {
		require.NoError(t, SyncCartLines(t.Context(), dj,
			pricingTenant(), protocol, syncedCartID,
			[]Line{{ProductID: 7, Quantity: 2}}))
		assert.Equal(t, map[string]any{"agentProtocol": protocol},
			(*body)["attribution"], protocol)
	}
}

// 60 of the 100 products of a full cart give way to 60 others: the store
// is sent the new list in one call, never both lists' products, and the
// call counts once against its limit on a cart's writes. One product more
// is the store's to refuse.
func TestSyncCartLinesReplacesAFullCartInOneCall(t *testing.T) {
	const limit = 100
	dj, calls, body := listDjango(t, limit)
	var lines []Line
	var want []any
	for id := int64(61); id <= 60+limit; id++ {
		lines = append(lines, Line{ProductID: id, Quantity: 1})
		want = append(want, map[string]any{
			"product": float64(id), "quantity": float64(1)})
	}

	require.NoError(t, SyncCartLines(t.Context(), dj, pricingTenant(),
		ProtocolUCP, syncedCartID, lines))
	assert.Equal(t, []string{"PUT /api/v1/cart/item"}, *calls)
	assert.Equal(t, want, (*body)["items"])

	err := SyncCartLines(t.Context(), dj, pricingTenant(), ProtocolUCP,
		syncedCartID, append(lines, Line{ProductID: 1, Quantity: 1}))
	assert.Equal(t, &django.CartLineLimitError{
		Limit: limit, Detail: "Full."}, err)
}

// A product named on several lines is one cart line of their sum: the
// store refuses a list that names one twice.
func TestSyncCartLinesSumsTheLinesOfOneProduct(t *testing.T) {
	dj, _, body := listDjango(t, 100)

	require.NoError(t, SyncCartLines(t.Context(), dj, pricingTenant(),
		ProtocolUCP, syncedCartID, []Line{
			{ProductID: 1, Quantity: 1}, {ProductID: 1, Quantity: 4},
		}))

	assert.Equal(t, []any{map[string]any{
		"product": float64(1), "quantity": float64(5),
	}}, (*body)["items"])
}

// The store's ids are positive numbers, so no other id reaches it.
func TestProductIDIsAPositiveNumber(t *testing.T) {
	id, ok := ProductID("42")
	assert.True(t, ok)
	assert.Equal(t, int64(42), id)
	for _, ref := range []string{"", "0", "-1", "1.0", "sku", "9223372036854775808"} {
		_, ok := ProductID(ref)
		assert.False(t, ok, ref)
	}
}

// A quantity that is not a count is refused, never folded into another
// line of its product, and a product's sum stays within MaxQuantity, so
// it cannot wrap.
func TestMergeLinesRefusesWhatIsNotACount(t *testing.T) {
	merged, err := MergeLines([]Line{
		{ProductID: 7, Quantity: 2}, {ProductID: 3, Quantity: 1},
		{ProductID: 7, Quantity: 1},
	})
	require.NoError(t, err)
	assert.Equal(t, []Line{{ProductID: 7, Quantity: 3},
		{ProductID: 3, Quantity: 1}}, merged)

	for name, lines := range map[string][]Line{
		"zero":     {{ProductID: 7, Quantity: 2}, {ProductID: 7}},
		"negative": {{ProductID: 7, Quantity: 2}, {ProductID: 7, Quantity: -1}},
		"a sum past the bound": {{ProductID: 7, Quantity: MaxQuantity},
			{ProductID: 7, Quantity: 1}},
		"a line past the bound": {{ProductID: 7, Quantity: MaxQuantity + 1}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := MergeLines(lines)
			assert.ErrorIs(t, err, ErrInvalidQuantity)
		})
	}
}
