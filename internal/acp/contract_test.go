package acp

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django/djangotest"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

func compileACP(t *testing.T, def string) *jsonschema.Schema {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "schemas", "acp",
		"2026-04-17", "schema.agentic_checkout.json")
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	raw, err := jsonschema.UnmarshalJSON(f)
	require.NoError(t, err)

	c := jsonschema.NewCompiler()
	require.NoError(t, c.AddResource("acp-checkout.json", raw))
	schema, err := c.Compile("acp-checkout.json#/$defs/" + def)
	require.NoError(t, err)
	return schema
}

func roundTrip(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(raw)))
	require.NoError(t, err)
	return doc
}

func testTenant() *tenant.Tenant {
	return &tenant.Tenant{
		SchemaName:      "public",
		StoreName:       "Test Store",
		DefaultLocale:   "el",
		DefaultCurrency: "EUR",
		PrimaryDomain:   "shop.example.test",
		Domain:          "shop.example.test",
		// A store that takes discount codes.
		Features: django.StoreFeatures{Promotions: true},
	}
}

// readFixture is a recorded Django body.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures",
		"django", name))
	require.NoError(t, err)
	return b
}

func fixtureDjango(t *testing.T, cartFixture ...string) *django.Client {
	t.Helper()
	return fixtureWithPrivacy(t, readFixture(t, "content_page_privacy.json"),
		cartFixture...)
}

func fixtureWithPrivacy(
	t *testing.T, privacy []byte, cartFixture ...string,
) *django.Client {
	t.Helper()
	fixture := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			b, err := os.ReadFile(filepath.Join("..", "..", "testdata",
				"fixtures", "django", name))
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		}
	}
	cart := "cart_with_items.json"
	if len(cartFixture) > 0 {
		cart = cartFixture[0]
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cart", fixture(cart))
	mux.HandleFunc("GET /api/v1/content-page/terms",
		fixture("content_page_terms.json"))
	mux.HandleFunc("GET /api/v1/content-page/privacy",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(privacy)
		})
	mux.HandleFunc("GET /api/v1/pay_way", fixture("pay_way.json"))
	mux.HandleFunc("GET /api/v1/agent/internal/order/b9be45e5-6062-4976-ae7b-2c31eb2ad689",
		fixture("order_by_uuid.json"))
	mux.HandleFunc("GET /api/v1/pay_way/1", fixture("pay_way_1.json"))
	mux.HandleFunc("GET /api/v1/pay_way/2", fixture("pay_way_2.json"))
	mux.HandleFunc("GET /api/v1/shipping/options",
		fixture("shipping_options.json"))
	mux.HandleFunc("POST /api/v1/cart/quote", djangotest.Store{
		Cart:            readFixture(t, cart),
		ShippingOptions: readFixture(t, "shipping_options.json"),
		PayWays: map[int64][]byte{
			1: readFixture(t, "pay_way_1.json"),
			2: readFixture(t, "pay_way_2.json"),
		},
	}.Quote)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	log := slog.New(slog.DiscardHandler)
	return django.New(srv.URL+"/api/v1", "api.example.test", "secret",
		5*time.Second, log, obs.NewMetrics())
}

func TestRenderMatchesCheckoutSessionSchema(t *testing.T) {
	sessionSchema := compileACP(t, "CheckoutSession")
	withOrderSchema := compileACP(t, "CheckoutSessionWithOrder")
	tn := testTenant()
	dj := fixtureDjango(t)

	newSession := func() *checkout.Session {
		return checkout.NewSession("public", tn.Domain, "acp",
			"29eb4495-e018-45e7-b59c-6646302bd4ef")
	}

	t.Run("fresh session is not_ready_for_payment", func(t *testing.T) {
		s := newSession()
		s.Recompute()
		payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
		require.NoError(t, err)
		require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))

		assert.Equal(t, "not_ready_for_payment", payload.Status)
		assert.NotEmpty(t, payload.Messages)
		assert.Contains(t, payload.ContinueURL, "/cart/claim?uuid=")
		require.Len(t, payload.LineItems, 1)
		assert.EqualValues(t, 46468, payload.LineItems[0].Item.UnitAmount)

		// Legal links must land on pages the storefront serves; the
		// terms link used to point at a route that does not exist.
		links := map[string]string{}
		for _, l := range payload.Links {
			links[l.Type] = l.URL
		}
		assert.Equal(t, "https://shop.example.test/terms-of-use",
			links["terms_of_use"])
		assert.Equal(t, "https://shop.example.test/privacy-policy",
			links["privacy_policy"])
	})

	t.Run("filled session is ready_for_payment with COD available",
		func(t *testing.T) {
			s := newSession()
			s.Buyer = checkout.Buyer{
				FirstName: "Μαρία", LastName: "Παπαδοπούλου",
				Email: "maria@example.test", Phone: "+306912345678",
			}
			s.Fulfillment = checkout.Fulfillment{
				Kind:         checkout.FulfillmentHomeDelivery,
				ProviderCode: "acs",
				CountryCode:  "GR", City: "Αθήνα", Zipcode: "10431",
				Street: "Πανεπιστημίου 12",
			}
			// Readiness derives from buyer + fulfillment alone on ACP;
			// the handler then selects the store's collect-later method
			// for the delivery (the fixture's cash on delivery, id 1).
			s.Recompute()
			s.PayWayID = 1
			require.Equal(t, checkout.StatusReadyForComplete, s.Status)

			payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
			require.NoError(t, err)
			require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))

			assert.Equal(t, "ready_for_payment", payload.Status)
			require.NotNil(t, payload.FulfillmentDetails)
			assert.Equal(t, "GR", payload.FulfillmentDetails.Address.Country)
			require.NotEmpty(t, payload.SelectedFulfillmentOptions)
			assert.Equal(t, "acs:home_delivery",
				payload.SelectedFulfillmentOptions[0].OptionID)
		})

	t.Run("completed session validates as CheckoutSessionWithOrder",
		func(t *testing.T) {
			s := newSession()
			s.Status = checkout.StatusCompleted
			s.OrderID = 684
			s.OrderUUID = "b9be45e5-6062-4976-ae7b-2c31eb2ad689"
			payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
			require.NoError(t, err)
			require.NoError(t,
				withOrderSchema.Validate(roundTrip(t, payload)))
			require.NotNil(t, payload.Order)
			assert.Equal(t, s.ID, payload.Order.CheckoutSessionID)
			// Renamed after the sale: the line shows what was sold.
			require.Len(t, payload.LineItems, 1)
			assert.Equal(t, "Ιταλικά Ζυμαρικά Classic",
				payload.LineItems[0].Name)
			assert.Equal(t, "Ιταλικά Ζυμαρικά Classic",
				payload.LineItems[0].Item.Name)
			assert.Equal(t, "369773", payload.LineItems[0].Item.ID)
		})

	t.Run("a store with promotions declares the discount extension", func(t *testing.T) {
		s := newSession()
		s.Recompute()
		payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
		require.NoError(t, err)
		require.Len(t, payload.Capabilities.Extensions, 1)
		ext := payload.Capabilities.Extensions[0]
		assert.Equal(t, "discount", ext.Name)
		assert.Contains(t, ext.Extends, "$.CheckoutSession.discounts")
		require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))
	})

	t.Run("a store with promotions off declares no discount extension",
		func(t *testing.T) {
			off := testTenant()
			off.Features.Promotions = false
			s := newSession()
			s.Recompute()
			payload, err := Render(t.Context(), dj, off, testLinks(off), s)
			require.NoError(t, err)
			assert.Empty(t, payload.Capabilities.Extensions)
			require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))
		})

	t.Run("applied coupon renders discounts and totals", func(t *testing.T) {
		couponDj := fixtureDjango(t, "cart_with_coupon.json")
		s := newSession()
		s.DiscountCodes = []string{"SAVE10"}
		s.Recompute()

		payload, err := Render(t.Context(), couponDj, tn, testLinks(tn), s)
		require.NoError(t, err)
		require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))

		require.NotNil(t, payload.Discounts)
		assert.Equal(t, []string{"SAVE10"}, payload.Discounts.Codes)
		require.Len(t, payload.Discounts.Applied, 1)
		applied := payload.Discounts.Applied[0]
		assert.Equal(t, "SAVE10", applied.Code)
		assert.Equal(t, "SAVE10", applied.Coupon.ID)
		assert.EqualValues(t, 9294, applied.Amount)
		assert.False(t, applied.Automatic)
		assert.Empty(t, payload.Discounts.Rejected)

		// Totals: 92936 subtotal, positive 9294 discount row, total
		// already reduced.
		byType := map[string]int64{}
		for _, total := range payload.Totals {
			byType[total.Type] = total.Amount
		}
		assert.EqualValues(t, 9294, byType["discount"])
		assert.EqualValues(t, 83642, byType["total"])
	})

	t.Run("rejected code renders discounts.rejected and a warning",
		func(t *testing.T) {
			s := newSession()
			s.DiscountCodes = []string{"DEAD"}
			s.RejectedDiscounts = []checkout.DiscountRejection{{
				Code:    "DEAD",
				Reason:  "discount_code_expired",
				Message: "The promotion has ended",
			}}
			s.Recompute()

			payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
			require.NoError(t, err)
			require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))

			require.NotNil(t, payload.Discounts)
			assert.Empty(t, payload.Discounts.Applied)
			require.Len(t, payload.Discounts.Rejected, 1)
			rej := payload.Discounts.Rejected[0]
			assert.Equal(t, "DEAD", rej.Code)
			assert.Equal(t, "discount_code_expired", rej.Reason)
			assert.Equal(t, "The promotion has ended", rej.Message)

			var warning *Message
			for i := range payload.Messages {
				if payload.Messages[i].Type == "warning" {
					warning = &payload.Messages[i]
				}
			}
			require.NotNil(t, warning, "rejections surface as warnings")
			assert.Equal(t, "discount_code_expired", warning.Code)
			assert.Equal(t, "$.discounts.codes", warning.Param)

			// No discount totals row without an applied discount.
			for _, total := range payload.Totals {
				assert.NotEqual(t, "discount", total.Type)
			}
		})

	t.Run("canceled session keeps the shared status name", func(t *testing.T) {
		s := newSession()
		s.Status = checkout.StatusCanceled
		payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
		require.NoError(t, err)
		require.NoError(t, sessionSchema.Validate(roundTrip(t, payload)))
		assert.Equal(t, "canceled", payload.Status)
	})
}

// testSite is a storefront built with el as its default language.
var testSite = storefront.NewSite("el")

// testOrderRetry sends an unanswered order up to three times, quickly.
var testOrderRetry = checkout.OrderRetry{
	Attempts: 3, Delay: 10 * time.Millisecond,
}

// testLinks are tn's storefront pages in its default language.
func testLinks(tn *tenant.Tenant) storefront.Links {
	return testSite.Links(tn.Domain, tn.DefaultLocale)
}

func TestRenderUnavailablePrivacy(t *testing.T) {
	tn := testTenant()
	dj := fixtureWithPrivacy(t, []byte(`{"slug":"privacy","contentHashes":{}}`))
	s := checkout.NewSession("public", tn.Domain, "acp", renderSessionCart)
	s.Buyer = checkout.Buyer{
		FirstName: "Μαρία", LastName: "Παπαδοπούλου",
		Email: "maria@example.test", Phone: "+306912345678",
	}
	s.Fulfillment = checkout.Fulfillment{
		Kind: checkout.FulfillmentHomeDelivery, ProviderCode: "acs",
		CountryCode: "GR", City: "Αθήνα", Zipcode: "10431",
		Street: "Πανεπιστημίου 12", RegionID: "GR-14",
	}
	s.PayWayID = 1
	s.Recompute()
	require.Equal(t, checkout.StatusReadyForComplete, s.Status)

	schema := compileACP(t, "CheckoutSession")
	for _, id := range []int64{1, 0} {
		s.PayWayID = id
		payload, err := Render(t.Context(), dj, tn, testLinks(tn), s)
		require.NoError(t, err)
		require.NoError(t, schema.Validate(roundTrip(t, payload)))
		assert.Equal(t, "not_ready_for_payment", payload.Status)
		assert.Equal(t, []Message{{
			Type: "error", Code: "unsupported",
			ContentType: "plain", Param: "$.links[1]",
			Content: "The store has not published its privacy policy in this " +
				"checkout's language, so no order can be placed until it does. " +
				"Do not complete or start another checkout: tell the buyer to contact the store.",
		}}, payload.Messages)
	}

	s.PayWayID = 1
	payload, err := Render(t.Context(), fixtureDjango(t), tn, testLinks(tn), s)
	require.NoError(t, err)
	require.NoError(t, schema.Validate(roundTrip(t, payload)))
	assert.Equal(t, "ready_for_payment", payload.Status)
	assert.Empty(t, payload.Messages)
}
