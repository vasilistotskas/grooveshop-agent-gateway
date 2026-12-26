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

// A stated budget reaches the search as its price filter, so the products
// suggested are within it (#235).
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

// A tool's failure reaches the shopper in their language with the tool's
// reason, never as the tool's English text (#240).
func TestSystemPromptExplainsFailuresInTheReplysLanguage(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "in the language of your reply: give the reason the tool gave, never its English text")
	assert.NotContains(t, p, "tool's own words")
}

// The cart changes only when the shopper asks: Gemini added a product
// unasked to try a coupon (#240).
func TestSystemPromptChangesTheCartOnlyWhenAsked(t *testing.T) {
	prompt := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, prompt,
		"change the cart only when the shopper asks for that change")
	// Asked for "2 of that one" after a list of a model in three colours,
	// Gemini added the white one unasked (staging, 2026-12-01).
	assert.Contains(t, prompt, "ask which one before adding it")
}

// Asked about loyalty points, Gemini said the store had none (it has
// them), and asked to match a price, that "our prices are fixed": neither
// came from a tool (staging, 2026-12-01). What no tool showed is unknown,
// never absent.
func TestSystemPromptClaimsNoStoreFactNoToolShowed(t *testing.T) {
	assert.Contains(t, systemPrompt(testTenant(), "el", "", false),
		"Never say the store lacks something")
}

// Amounts are the tools' own, written as the reply's language writes
// money, so one reply never mixes 19.99 € and 19,99 € (#240).
func TestSystemPromptWritesAmountsInTheReplysLanguage(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "never round or recompute it")
	assert.Contains(t, p, "written the way the language of your reply writes money")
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
	assert.Contains(t, p, "with the store's reason, in the language of your reply")

	tn.Features.Promotions = false
	assert.NotContains(t, systemPrompt(tn, tn.DefaultLocale, "", false), "coupon")
}

// A guest's order opens by its number with the email it was placed with,
// so the assistant asks for both; a signed-in shopper's own orders open
// by number alone, and the email is asked for only when none opens.
func TestSystemPromptTracksAnOrderByItsNumber(t *testing.T) {
	guest := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, guest, "track_order with the order number")
	assert.Contains(t, guest, "ask for both, never guess either")

	signedIn := systemPrompt(testTenant(), "el", "", true)
	assert.Contains(t, signedIn, "their own orders open by number alone")
	assert.Contains(t, signedIn, "ask for the email it was placed with")
}

// The line before a tool call was written in English on a Greek message
// ("I'll check the catalog again..."): the model reads it as a working
// note, not as the reply (#246).
func TestSystemPromptPutsTheLineBeforeAToolCallInTheReplysLanguage(
	t *testing.T,
) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "Every word you write reaches the shopper, so all "+
		"of it is in that language: the line before a tool call is part of "+
		"the reply, not a working note, so write it in that language too, "+
		"or write nothing before your tools.")
}

// The law has the price per unit stand beside a price, in words too.
func TestSystemPromptHasThePricePerUnitSaidWithThePrice(t *testing.T) {
	p := systemPrompt(testTenant(), "el", "", false)
	assert.Contains(t, p, "pricePerUnit")
	assert.Contains(t, p, "say it every time you say that price")
}
