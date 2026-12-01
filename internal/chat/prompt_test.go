package chat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

func testTenant() *tenant.Tenant {
	return &tenant.Tenant{
		SchemaName:      "demostore",
		StoreName:       "Demo Store",
		DefaultLocale:   "el",
		DefaultCurrency: "EUR",
		Domain:          "shop.example.test",
	}
}

func TestSystemPromptWithoutCart(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "Demo Store")
	assert.Contains(t, p, "shop.example.test")
	assert.Contains(t, p, "no active cart")
	assert.Contains(t, p, "NEVER happens in chat")
}

func TestSystemPromptIsTenantNeutral(t *testing.T) {
	tn := testTenant()
	tn.DefaultLocale = "de"
	p := systemPrompt(tn, tn.DefaultLocale, "", false)
	assert.Contains(t, p, "reply in German (de)")
	assert.NotContains(t, p, "Greek")
	assert.NotContains(t, p, "Greece")
	assert.NotContains(t, p, "ACS")
	assert.NotContains(t, p, "BOX NOW")
}

// Reviews are a store feature: the assistant offers them only to a store
// that has them on, as only that store is served the review tool.
func TestSystemPromptOffersReviewsOnlyWithThem(t *testing.T) {
	tn := testTenant()
	assert.NotContains(t, systemPrompt(tn, tn.DefaultLocale, "", false), "reviews")

	tn.Features.ProductReviews = true
	assert.Contains(t, systemPrompt(tn, tn.DefaultLocale, "", false), "categories, reviews, carts")
}

// A failed tool is reported as one: the assistant had claimed a cart
// update that never reached the shopper's cart, then blamed a "cartId
// mix-up" no tool reported.
func TestSystemPromptReportsFailuresAsTheToolGaveThem(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "never claim the action succeeded")
	assert.Contains(t, p, "never give a cause the tool did not")
}

// The assistant answers in the shopper's language, and when that is
// unclear in the turn's: an English question on /en was answered in
// Greek because the prompt named only the store's default.
func TestSystemPromptNamesTheTurnsLanguage(t *testing.T) {
	p := systemPrompt(testTenant(), "en", "", false)
	assert.Contains(t, p, "language of the shopper's latest message")
	assert.Contains(t, p, "reply in English (en)")
	assert.NotContains(t, p, "(el)")
}

// The assistant offered "programming books" in a phone-accessory store:
// nothing may be named that no tool showed.
func TestSystemPromptGroundsEveryNamedProduct(t *testing.T) {
	assert.Contains(t, systemPrompt(testTenant(), "el", "", false),
		"Never mention a product, category or brand that no tool result")
}

// A return window answered from the model's own knowledge is right only
// by chance: policy answers come from the policies tool alone.
func TestSystemPromptAnswersPoliciesFromTheTool(t *testing.T) {
	assert.Contains(t, systemPrompt(testTenant(), "el", "", false),
		"returns and the store's policies only from get_store_policies")
}

// A stated budget reaches the search as its price filter, so the cards
// the widget shows are within it (#235).
func TestSystemPromptAppliesAStatedBudget(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "pass it to search_products as priceMax")
	assert.Contains(t, p, "suggest only products whose price is within it")
}

// A turn has few model calls: independent lookups go out together, not
// one per call (#235: five searches used five of six calls).
func TestSystemPromptBatchesIndependentLookups(t *testing.T) {
	assert.Contains(t, systemPrompt(testTenant(), "el", "", false),
		"request them together in one step")
}

func TestSystemPromptWithCart(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "cart-uuid-1", false)
	assert.Contains(t, p, "cart-uuid-1")
	assert.NotContains(t, p, "no active cart")
}

// A signed-in shopper's cart is bound outside the model: the prompt
// neither names a cart id to pass nor mentions the token.
func TestSystemPromptForASignedInShopper(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "cart-uuid-1", true)
	assert.Contains(t, p, "omit cartId")
	assert.NotContains(t, p, "cart-uuid-1")
	assert.NotContains(t, p, "no active cart")
	assert.NotContains(t, strings.ToLower(p), "token")
}

// Coupon guidance comes with the coupon tools, which need promotions.
func TestSystemPromptOffersCouponsOnlyWithPromotions(t *testing.T) {
	tn := testTenant()
	tn.Features.Promotions = true
	p := systemPrompt(tn, tn.DefaultLocale, "", false)
	assert.Contains(t, p, "apply_coupon")
	assert.Contains(t, p, "never invent or guess codes")
	assert.Contains(t, p, "in the tool's own words")

	tn.Features.Promotions = false
	assert.NotContains(t, systemPrompt(tn, tn.DefaultLocale, "", false), "coupon")
}
