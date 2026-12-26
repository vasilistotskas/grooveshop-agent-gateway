package mcpsrv

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/storefront"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// fixtureHandlers answers every Django call with one recorded fixture,
// passing each request to seen first.
func fixtureHandlers(
	t *testing.T, name string, seen func(*http.Request),
) *handlers {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(
		"..", "..", "testdata", "fixtures", "django", name))
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			seen(r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}))
	t.Cleanup(srv.Close)
	log := slog.New(slog.DiscardHandler)
	dj := django.New(srv.URL+"/api/v1", "api.example.test", "secret",
		5*time.Second, log, obs.NewMetrics())
	return &handlers{deps: Deps{Site: testSite, Django: dj}}
}

// searchHandlers serves the recorded search fixture and reports the sort
// value each request carried upstream.
func searchHandlers(t *testing.T) (*handlers, *[]string) {
	t.Helper()
	var sorts []string
	h := fixtureHandlers(t, "search_product.json", func(r *http.Request) {
		sorts = append(sorts, r.URL.Query().Get("sort"))
	})
	return h, &sorts
}

func TestSearchProductsPricing(t *testing.T) {
	h, _ := searchHandlers(t)
	ctx := tenant.NewContext(t.Context(), cartTenant())

	_, out, err := h.searchProducts(ctx, nil, SearchProductsIn{Query: "phone"})
	require.NoError(t, err)
	require.Len(t, out.Products, 2)

	announced := out.Products[0]
	assert.Equal(t, "934.61", announced.EffectivePrice)
	assert.Equal(t, "983.8", announced.PriorPrice)
	assert.Equal(t, "5", announced.AnnouncedDiscountPercent)

	// A 30% markdown upstream, but no prior price: nothing is announced.
	plain := out.Products[1]
	assert.Equal(t, "125.78", plain.EffectivePrice)
	assert.Empty(t, plain.PriorPrice)
	assert.Empty(t, plain.AnnouncedDiscountPercent)
}

// A product's rating is made of its reviews, so a store with reviews off
// serves none.
func TestSearchProductsRatingNeedsReviews(t *testing.T) {
	h, _ := searchHandlers(t)
	tn := cartTenant()

	tn.Features.ProductReviews = true
	_, out, err := h.searchProducts(tenant.NewContext(t.Context(), tn),
		nil, SearchProductsIn{Query: "phone"})
	require.NoError(t, err)
	require.NotEmpty(t, out.Products)
	assert.Equal(t, "0.0", out.Products[0].Rating)

	tn.Features.ProductReviews = false
	_, out, err = h.searchProducts(tenant.NewContext(t.Context(), tn),
		nil, SearchProductsIn{Query: "phone"})
	require.NoError(t, err)
	require.NotEmpty(t, out.Products)
	for _, p := range out.Products {
		assert.Empty(t, p.Rating)
	}
}

func TestSearchProductsSort(t *testing.T) {
	ctx := tenant.NewContext(t.Context(), cartTenant())

	for _, sort := range []string{"", "effectivePrice", "-effectivePrice"} {
		h, sorts := searchHandlers(t)
		_, _, err := h.searchProducts(ctx, nil,
			SearchProductsIn{Query: "phone", Sort: sort})
		require.NoError(t, err, sort)
		assert.Equal(t, []string{sort}, *sorts)
	}

	for _, sort := range []string{"finalPrice", "-finalPrice", "price"} {
		h, sorts := searchHandlers(t)
		_, _, err := h.searchProducts(ctx, nil,
			SearchProductsIn{Query: "phone", Sort: sort})
		require.Error(t, err, sort)
		assert.Contains(t, err.Error(), "effectivePrice")
		assert.Empty(t, *sorts, "a refused sort never reaches Django")
	}
}

func TestPriceOf(t *testing.T) {
	cases := []struct {
		name                  string
		in                    django.Pricing
		effective, prior, pct string
		perUnit               string
		note                  string
	}{
		{
			name:      "announced reduction",
			in:        django.Pricing{EffectivePrice: "27.00", PriorPrice: "30.00", AnnouncedDiscountPercent: "10"},
			effective: "27.00", prior: "30.00", pct: "10",
			note: "27.00 EUR (VAT included), 10% off 30.00 EUR, its lowest " +
				"price in the 30 days before the reduction",
		},
		{
			name:      "promotion-lowered price, not announceable",
			in:        django.Pricing{EffectivePrice: "27.00"},
			effective: "27.00",
			note:      "27.00 EUR (VAT included)",
		},
		{
			name: "sold by volume, on an announced reduction",
			in: django.Pricing{
				EffectivePrice: "6.5", PriorPrice: "7.5",
				AnnouncedDiscountPercent: "13",
				PricePerUnit: &django.PricePerUnit{
					Amount: "8.67", PriorAmount: "10.0",
					Per: "l", Quantity: "750.0", Unit: "ml",
				},
			},
			effective: "6.5", prior: "7.5", pct: "13",
			perUnit: "8.67 EUR per litre (at priorPrice: 10.00 EUR per litre)",
			note: "6.5 EUR (VAT included), 13% off 7.5 EUR, its lowest " +
				"price in the 30 days before the reduction; 8.67 EUR per " +
				"litre (at priorPrice: 10.00 EUR per litre)",
		},
		{
			name: "price not recorded yet",
			in:   django.Pricing{},
			note: "price being updated, see the product page",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := priceOf(tc.in, "EUR")
			assert.Equal(t, "EUR", s.Currency)
			assert.Equal(t, tc.effective, s.EffectivePrice)
			assert.Equal(t, tc.prior, s.PriorPrice)
			assert.Equal(t, tc.pct, s.AnnouncedDiscountPercent)
			assert.Equal(t, tc.perUnit, s.PricePerUnit)
			assert.Equal(t, tc.note, priceNote(&s))
		})
	}
}

// Every reference unit Django has is said as a word.
func TestPricePerUnitOf(t *testing.T) {
	for per, want := range map[string]string{
		"kg": "kilogram", "l": "litre", "m": "metre",
		"m2": "square metre", "m3": "cubic metre", "wash": "wash",
		"dose": "dose", "piece": "piece",
	} {
		assert.Equal(t, "0.50 EUR per "+want, pricePerUnitOf(
			&django.PricePerUnit{Amount: "0.5", Per: per}, "EUR"), per)
	}
	assert.Empty(t, pricePerUnitOf(nil, "EUR"), "no net quantity")
	assert.Empty(t, pricePerUnitOf(&django.PricePerUnit{Per: "l"}, "EUR"),
		"no amount is never said as 0.00")
}

// The catalogue tools carry Django's price per unit, of the prior price
// too.
func TestCatalogueAnswersCarryThePricePerUnit(t *testing.T) {
	ctx := tenant.NewContext(t.Context(), cartTenant())

	search, _ := searchHandlers(t)
	_, found, err := search.searchProducts(
		ctx, nil, SearchProductsIn{Query: "phone"})
	require.NoError(t, err)
	require.Len(t, found.Products, 2)
	assert.Equal(t, "1246.15 EUR per litre (at priorPrice: 1311.73 EUR "+
		"per litre)", found.Products[0].PricePerUnit)
	assert.Empty(t, found.Products[1].PricePerUnit)

	product := fixtureHandlers(t, "product_detail.json",
		func(*http.Request) {})
	res, out, err := product.getProduct(ctx, nil, GetProductIn{ProductID: 1})
	require.NoError(t, err)
	assert.Equal(t, "929.36 EUR per kilogram", out.PricePerUnit)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, text.Text, "(VAT included); 929.36 EUR per kilogram, ")
}

// testSite is a storefront built with el as its default language.
var testSite = storefront.NewSite("el")
