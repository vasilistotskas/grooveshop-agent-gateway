package chat

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcpsrv"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// quietRecorder is the chat's tool recorder, logging nowhere.
func quietRecorder() mcptool.Recorder {
	return mcptool.Recorder{Server: mcptool.ServerChat,
		Log: slog.New(slog.DiscardHandler)}
}

// offeredNames lists the tools the bridge offers the model for a store
// with features, over the shared server that carries every tool.
func offeredNames(t *testing.T, features django.StoreFeatures) []string {
	t.Helper()
	server := mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test"})
	br, err := newBridge(t.Context(), server, quietRecorder())
	require.NoError(t, err)
	t.Cleanup(br.close)
	tools, err := br.tools(t.Context(), features)
	require.NoError(t, err)
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.GetFunction().Name)
	}
	return names
}

// The bridge shares one server across stores, so it leaves out a tool
// whose feature the store switched off — and only an offered tool is
// callable, so the model cannot reach it either.
func TestBridgeOffersOnlyTheStoreTools(t *testing.T) {
	every := offeredNames(t, mcpsrv.EveryFeature)
	assert.Contains(t, every, "get_product_reviews")
	// /mcp's alone: the UCP tools need `meta` a model cannot supply, the
	// account tools a linked bearer, and create_cart's cart would never
	// reach the shopper.
	for _, name := range []string{"create_checkout", "complete_checkout",
		"get_order", "my_orders", "create_cart"} {
		assert.NotContains(t, every, name)
	}

	noReviews := mcpsrv.EveryFeature
	noReviews.ProductReviews = false
	offered := offeredNames(t, noReviews)
	assert.NotContains(t, offered, "get_product_reviews")
	assert.Len(t, offered, len(every)-1)
}

// A tool handler that panics reaches the model as a failed call, and the
// process lives on: the SDK runs a handler on a goroutine of its own, out
// of reach of any HTTP recover. Here the store's client is missing, so
// the first call to it dereferences nil.
func TestBridgeReportsAPanickingToolAsAFailure(t *testing.T) {
	server := mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test",
		Log: slog.New(slog.DiscardHandler)})
	ctx := tenant.NewContext(t.Context(), testTenant())
	br, err := newBridge(ctx, server, quietRecorder())
	require.NoError(t, err)
	t.Cleanup(br.close)
	_, err = br.tools(ctx, mcpsrv.EveryFeature)
	require.NoError(t, err)

	text, _, failed, err := br.call(ctx, "list_categories", map[string]any{})

	require.NoError(t, err)
	assert.True(t, failed)
	assert.True(t, strings.HasPrefix(text, "ERROR: "), text)
	assert.Contains(t, text, `"code":"unavailable"`)
}

// A cart tool that fails reaches the model as a failure, with the cause
// the tool knows, and the turn does not tell the widget the cart
// changed: the assistant had claimed adds the shopper's cart never got.
// Django adds to a new guest cart when it cannot reach the one named (a
// signed-in shopper's cart is one) and answers 201 for it, as here. The
// cart is the shopper's own, so the model is never told to create one.
func TestBridgeReportsAFailedCartToolAsAFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost &&
				strings.HasSuffix(r.URL.Path, "/cart/item") {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id": 7,
					"cartId": "0b7d5a52-8f6e-4c1d-9d2a-5e4f3c2b1a09",
					"product": {"id": 64}, "quantity": 1,
					"finalPrice": 9.9, "totalPrice": 9.9}`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
	t.Cleanup(srv.Close)
	log := slog.New(slog.DiscardHandler)
	server := mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test",
		Django: django.New(srv.URL+"/api/v1", "api.example.test", "secret",
			5*time.Second, log, obs.NewMetrics()), Log: log})
	ctx := tenant.NewContext(t.Context(), testTenant())
	br, err := newBridge(ctx, server, quietRecorder())
	require.NoError(t, err)
	t.Cleanup(br.close)
	_, err = br.tools(ctx, mcpsrv.EveryFeature)
	require.NoError(t, err)

	text, _, failed, err := br.call(ctx, "add_to_cart", map[string]any{
		"cartId": "6f1c1f3e-2d6a-4b0f-9a3e-2f6d6c1b9a10", "productId": 64})

	require.NoError(t, err)
	assert.True(t, failed)
	assert.True(t, strings.HasPrefix(text, "ERROR: "), text)
	assert.Contains(t, text, `"code":"cart_unreachable"`)
	assert.Contains(t, text, "reload the page and try again")
	assert.NotContains(t, text, "create_cart")
	_, mutated := br.cartState()
	assert.False(t, mutated)
}

// A refused cart token reaches the model as the cart being unreachable,
// marks nothing mutated, and is recorded on the token the turn's done
// event reads.
func TestBridgeReportsARefusedCartToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.Header.Get("X-Cart-Id"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail": "The cart token is invalid."}`))
		}))
	t.Cleanup(srv.Close)
	log := slog.New(slog.DiscardHandler)
	server := mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test",
		Django: django.New(srv.URL+"/api/v1", "api.example.test", "secret",
			5*time.Second, log, obs.NewMetrics()), Log: log})
	tok, err := django.ParseCartToken("Zk3n_Q8vX2-rT5yLmW9aB4cD7eF0gH1iJ6k")
	require.NoError(t, err)
	ctx := django.WithCartToken(
		tenant.NewContext(t.Context(), testTenant()), tok)
	br, err := newBridge(ctx, server, quietRecorder())
	require.NoError(t, err)
	t.Cleanup(br.close)
	_, err = br.tools(ctx, mcpsrv.EveryFeature)
	require.NoError(t, err)

	text, _, failed, err := br.call(ctx, "add_to_cart", map[string]any{
		"cartId": "6f1c1f3e-2d6a-4b0f-9a3e-2f6d6c1b9a10", "productId": 64})

	require.NoError(t, err)
	assert.True(t, failed)
	assert.True(t, strings.HasPrefix(text, "ERROR: "), text)
	assert.Contains(t, text, "could not be reached")
	_, mutated := br.cartState()
	assert.False(t, mutated)
	assert.True(t, tok.Refused())
}

// failingTransport is a client transport whose connection cannot be
// opened.
type failingTransport struct{}

func (failingTransport) Connect(context.Context) (mcp.Connection, error) {
	return nil, errors.New("no connection")
}

// A bridge whose client cannot connect leaves no server session behind:
// nothing else would ever close it.
func TestBridgeClosesTheServerSessionWhenTheClientCannotConnect(
	t *testing.T,
) {
	server := mcpsrv.NewChatServer(mcpsrv.Deps{Version: "test"})
	serverT, _ := mcp.NewInMemoryTransports()
	_, err := connectBridge(t.Context(), server, quietRecorder(), serverT,
		failingTransport{})
	require.ErrorContains(t, err, "no connection")
	assert.Empty(t, slices.Collect(server.Sessions()))
}
