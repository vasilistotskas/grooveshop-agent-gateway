package django

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests decode fixtures recorded from the real dev API, so they prove
// the hand-written DTOs decode a real response. They do not prove Django
// still sends a field: that is the consumer contract's job
// (TestDjangoConsumerContract in contract_test.go).

func decodeFixture[T any](t *testing.T, name string) T {
	t.Helper()
	var out T
	dec := json.NewDecoder(bytes.NewReader(fixture(t, name)))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&out))
	return out
}

func TestDecodeProductDetail(t *testing.T) {
	p := decodeFixture[ProductDetail](t, "product_detail.json")

	assert.Equal(t, int64(1), p.ID)
	assert.Equal(t, "including-hope", p.Slug)
	assert.Equal(t, new(int64(262)), p.Category)
	assert.Equal(t, "464.68", p.EffectivePrice.String())
	assert.Empty(t, p.PriorPrice, "null prior price: nothing announced")
	assert.Empty(t, p.AnnouncedDiscountPercent)
	assert.Equal(t, "20.0", p.VatPercent.String())
	assert.Equal(t, 186, p.Stock)
	assert.True(t, p.Active)
	assert.Equal(t, "Portable Phone Charger", p.Translations["el"].Name)
	assert.False(t, p.PriceDropAlertsEnabled)
}

func TestDecodeProductFeed(t *testing.T) {
	page := decodeFixture[Page[ProductFeed]](t, "product_feed.json")

	require.Len(t, page.Results, 6)
	assert.Equal(t, &PricePerUnit{
		Amount: "8.0", PriorAmount: "10.0", Per: UnitLitre, Quantity: "750.0",
		Unit: UnitMillilitre,
	}, page.Results[0].PricePerUnit)
	assert.Nil(t, page.Results[5].PricePerUnit, "no net quantity")
}

func TestDecodeProductVariants(t *testing.T) {
	v := decodeFixture[ProductVariants](t, "product_variants.json")
	require.Len(t, v.Variants, 1)
	assert.Equal(t, int64(1), v.Variants[0].ID)
}

func TestDecodeProductReviewsPage(t *testing.T) {
	page := decodeFixture[Page[Review]](t, "product_reviews.json")

	assert.Equal(t, int64(1), page.Count)
	require.Len(t, page.Results, 1)
	r := page.Results[0]
	assert.Equal(t, 5, r.Rate)
	assert.True(t, r.IsVerifiedPurchase)
	assert.Equal(t, "Willie", r.User.FirstName)
	assert.NotEmpty(t, r.Translations["el"].Comment)
}

func TestDecodeSearchProduct(t *testing.T) {
	res := decodeFixture[SearchProductResponse](t, "search_product.json")

	assert.Equal(t, int64(123270), res.EstimatedTotalHits)
	require.Len(t, res.Results, 2)
	hit := res.Results[0]
	assert.Equal(t, int64(1528), hit.ID)
	assert.Equal(t, int64(510), hit.Master)
	assert.Equal(t, "934.61", hit.EffectivePrice.String())
	assert.Equal(t, "983.8", hit.PriorPrice.String())
	assert.Equal(t, "5", hit.AnnouncedDiscountPercent.String())
	assert.Empty(t, res.Results[1].PriorPrice)
	require.NotNil(t, hit.PricePerUnit)
	assert.Equal(t, "1311.73", hit.PricePerUnit.PriorAmount.String())
	assert.Nil(t, res.Results[1].PricePerUnit)
	assert.Equal(t, "el", hit.LanguageCode)
	assert.Equal(t, "product", hit.ContentType)
	assert.Equal(t, 250, hit.Stock)
}

func TestDecodeAgentFavourites(t *testing.T) {
	favs := decodeFixture[[]AgentFavourite](t, "agent_favourites.json")

	require.Len(t, favs, 3)
	announced := favs[0]
	assert.Equal(t, int64(6125), announced.ProductID)
	assert.Equal(t, "428.72", announced.EffectivePrice.String())
	assert.Equal(t, "476.35", announced.PriorPrice.String())
	assert.Equal(t, "10", announced.AnnouncedDiscountPercent.String())
	assert.Equal(t, "EUR", announced.Currency)
	assert.True(t, announced.InStock)
	assert.Equal(t, "17.91", favs[1].EffectivePrice.String())
	assert.Empty(t, favs[1].PriorPrice, "null prior price: nothing announced")
	assert.Empty(t, favs[1].AnnouncedDiscountPercent)
	assert.Empty(t, favs[2].EffectivePrice, "null while not recorded")
}

func TestDecodeTrending(t *testing.T) {
	res := decodeFixture[TrendingResponse](t, "search_trending.json")
	assert.Equal(t, 24, res.WindowHours)
	require.NotEmpty(t, res.Results)
	assert.Equal(t, "phone", res.Results[0].Query)
}

func TestDecodeCategories(t *testing.T) {
	cats := decodeFixture[[]Category](t, "categories_all.json")
	require.NotEmpty(t, cats)
	assert.Equal(t, int64(1), cats[0].ID)
	assert.Equal(t, "Bags & Luggage", cats[0].Translations["el"].Name)
	assert.Equal(t, 0, cats[0].Level)
}

func TestDecodeCartWithItems(t *testing.T) {
	c := decodeFixture[Cart](t, "cart_with_items.json")

	assert.Equal(t, "29eb4495-e018-45e7-b59c-6646302bd4ef", c.UUID)
	require.Len(t, c.Items, 1)
	require.NotNil(t, c.Items[0].PricePerUnit)
	assert.Equal(t, "929.36", c.Items[0].PricePerUnit.Amount.String())
	assert.Empty(t, c.Items[0].PricePerUnit.PriorAmount, "a line has none")
	assert.Equal(t, "929.36", c.TotalPrice.String())
	assert.Equal(t, "0.0", c.PromotionDiscount.String())
	assert.Equal(t, "929.36", c.FreeThresholdValue.String())
	assert.False(t, c.PromotionFreeShipping)
	assert.Empty(t, c.AppliedPromotions)
	assert.Empty(t, c.AppliedCoupons)
	assert.Equal(t, "0.0", c.TotalDiscountValue.String())
}

func TestDecodeCartWithCoupon(t *testing.T) {
	c := decodeFixture[Cart](t, "cart_with_coupon.json")

	assert.Equal(t, "92.94", c.PromotionDiscount.String())
	assert.False(t, c.PromotionFreeShipping)
	assert.Equal(t, "929.36", c.TotalPrice.String())
	// The items after the coupon: what "free above X" is judged on.
	assert.Equal(t, "836.42", c.FreeThresholdValue.String())
	assert.Equal(t, []AppliedPromotion{{
		PromotionID: 7, Name: "Save 10%", Code: "SAVE10",
		Amount: json.Number("92.94"),
	}}, c.AppliedPromotions)
	// A null rejection decodes to "": the code applies.
	assert.Equal(t, []AppliedCoupon{{
		Code: "SAVE10", Amount: json.Number("92.94"),
	}}, c.AppliedCoupons)
}

func TestDecodeCartAppliedCouponRejection(t *testing.T) {
	var c Cart
	dec := json.NewDecoder(strings.NewReader(`{"appliedPromotions":` +
		`[{"promotionId":3,"name":"2+1","code":null,"amount":10.79}],` +
		`"appliedCoupons":[{"code":"GAN20","amount":0,"freeShipping":false,` +
		`"gift":false,"rejection":"discount_code_not_applicable"}]}`))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&c))

	// An automatic promotion's null code decodes to "".
	assert.Empty(t, c.AppliedPromotions[0].Code)
	assert.Equal(t, "discount_code_not_applicable",
		c.AppliedCoupons[0].Rejection)
}

func TestDecodeOrderPricingBreakdown(t *testing.T) {
	o := decodeFixture[Order](t, "order_by_uuid.json")

	require.Len(t, o.Items, 1)
	assert.Equal(t, "Ιταλικά Ζυμαρικά Classic", o.Items[0].ProductName)
	assert.Equal(t, "PST-369773", o.Items[0].SKU)

	pb := o.PricingBreakdown
	assert.Equal(t, "64.67", pb.ItemsSubtotal.String())
	assert.Equal(t, "5.0", pb.Discount.String())
	assert.Equal(t, "0", pb.LoyaltyDiscount.String())
	assert.Equal(t, "0", pb.GiftCardAmount.String())
	assert.Equal(t, "64.17", pb.GrandTotal.String())
	assert.Equal(t, "EUR", pb.Currency)
	// A collect-later order awaits no online payment.
	assert.Empty(t, o.PaymentHoldExpiresAt)
	assert.Empty(t, o.PaymentDecidedBy)
}

// An online order awaiting its payment names when its link stops being
// payable and when Django will have decided it.
func TestDecodeOrderAwaitingPayment(t *testing.T) {
	o := decodeFixture[Order](t, "order_awaiting_payment.json")

	assert.Equal(t, "PENDING", o.Status)
	assert.Equal(t, "PENDING", o.PaymentStatus)
	assert.Equal(t, "2026-05-21T21:44:59.047689+03:00", o.PaymentHoldExpiresAt)
	assert.Equal(t, "2026-05-21T22:05:00+03:00", o.PaymentDecidedBy)
	assert.False(t, o.PaymentAwaitsReview)
}

// PayWayByID reads the detail serializer, a superset of the list's.
func TestDecodePayWayDetail(t *testing.T) {
	pw := decodeFixture[PayWay](t, "pay_way_detail.json")

	assert.EqualValues(t, 3, pw.ID)
	assert.Equal(t, "PAY_ON_DELIVERY", pw.Key)
	assert.True(t, pw.Active)
	assert.Equal(t, "cash_on_delivery", pw.ProviderCode)
	assert.Equal(t, SettlementCourierCash, pw.Settlement)
	assert.True(t, pw.IsCollectedLater())
	assert.Equal(t, "0.0", pw.Cost.String())
}

func TestDecodePayWays(t *testing.T) {
	page := decodeFixture[Page[PayWay]](t, "pay_way.json")

	require.Len(t, page.Results, 2)
	viva := page.Results[1]
	assert.Equal(t, "VIVA_WALLET", viva.Key)
	assert.Equal(t, "viva_wallet", viva.ProviderCode)
	assert.Equal(t, SettlementOnline, viva.Settlement)
	assert.True(t, viva.IsOnlineSettlement())
	assert.False(t, viva.IsCollectedLater())
	assert.Equal(t, "1.0", viva.Cost.String())
	cod := page.Results[0]
	assert.Equal(t, "PAY_ON_DELIVERY", cod.Key)
	assert.Equal(t, "cash_on_delivery", cod.ProviderCode)
	assert.Equal(t, SettlementCourierCash, cod.Settlement)
	assert.False(t, cod.IsOnlineSettlement())
	assert.True(t, cod.IsCollectedLater())
}

// The whole reason the booleans are gone. Go cannot tell a JSON member
// that is absent from one that is present and false, so the day Django
// drops the deprecated isOnlinePayment column every pay way would have
// decoded as "offline" and every caller would have believed it: online
// methods advertised to agents as collect-on-delivery instruments,
// card orders placed down the cash-on-delivery path.
//
// A settlement string has no such ambiguity — absent decodes to "",
// which is neither online nor collected-later, so each predicate says
// no and every branch fails closed.
func TestPayWaySettlementFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		payload   string
		online    bool
		collected bool
		known     bool
	}{
		{"online", `{"settlement":"online"}`, true, false, true},
		{"courier cash", `{"settlement":"courier_cash"}`, false, true, true},
		{"locker terminal", `{"settlement":"carrier_terminal"}`,
			false, true, true},
		{"bank transfer", `{"settlement":"offline_transfer"}`,
			false, true, true},
		{"member absent", `{"providerCode":"viva_wallet"}`,
			false, false, false},
		{"member empty", `{"settlement":""}`, false, false, false},
		{"value we do not know", `{"settlement":"crypto"}`,
			false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pw PayWay
			require.NoError(t, json.Unmarshal([]byte(tc.payload), &pw))

			assert.Equal(t, tc.online, pw.IsOnlineSettlement())
			assert.Equal(t, tc.collected, pw.IsCollectedLater())
			assert.Equal(t, tc.known, pw.HasKnownSettlement())
		})
	}
}

func TestDecodeReserveStock(t *testing.T) {
	res := decodeFixture[ReserveStockResult](t, "reserve_stock.json")
	assert.Equal(t, []int64{77, 78}, res.ReservationIDs)
	assert.NotEmpty(t, res.Message)

	shortfall := decodeFixture[StockShortfall](t, "reserve_stock_shortfall.json")
	assert.NotEmpty(t, shortfall.Detail)
	require.Len(t, shortfall.FailedItems, 1)
	assert.Equal(t, int64(5), shortfall.FailedItems[0].ProductID)
	assert.Equal(t, 1, shortfall.FailedItems[0].Available)
	assert.Equal(t, 3, shortfall.FailedItems[0].Requested)
}

func TestDecodeShippingOptions(t *testing.T) {
	opts := decodeFixture[[]ShippingOption](t, "shipping_options.json")

	require.Len(t, opts, 3)
	assert.Equal(t, "acs", opts[0].ProviderCode)
	assert.Equal(t, "home_delivery", opts[0].Kind)
	assert.Equal(t, "EUR", opts[0].Currency)
	assert.Equal(t, "boxnow", opts[2].ProviderCode)
	assert.Equal(t, "GR", opts[0].CountryCode)
	assert.False(t, opts[0].ExceedsMaxWeight)
	assert.False(t, opts[0].ExceedsParcelSize)
}

func TestDecodeFreeShippingInfo(t *testing.T) {
	info := decodeFixture[FreeShippingInfo](t, "free_shipping_info.json")
	assert.Equal(t, "EUR", info.Currency)
	assert.Equal(t, "GR", info.CountryCode)
	require.Len(t, info.Providers, 3)
}

func TestDecodeAcsStations(t *testing.T) {
	stations := decodeFixture[[]AcsStation](t, "acs_stations_nearest.json")
	require.NotEmpty(t, stations)
	s := stations[0]
	assert.Equal(t, "AAT", s.ExternalID)
	assert.Equal(t, "502", s.BranchCode)
	assert.Equal(t, "10434", s.PostalCode)
	assert.NotEmpty(t, s.Lat)
	assert.True(t, s.IsActive)
}

func TestDecodeBoxNowLocker(t *testing.T) {
	l := decodeFixture[BoxNowLocker](t, "boxnow_nearest.json")
	assert.Equal(t, "25", l.ID)
	assert.Equal(t, "apm", l.Type)
	assert.Equal(t, "11472", l.PostalCode)
}

func TestDecodePublicSettings(t *testing.T) {
	s := decodeFixture[PublicSettings](t, "settings_public.json")

	assert.Equal(t, "14", s.Settings[SettingReturnWindowDays])
	assert.Equal(t, ReturnFeesFree, s.Settings[SettingReturnFees])
}

func TestDecodeContentPage(t *testing.T) {
	p := decodeFixture[ContentPage](t, "content_page_return_policy.json")

	assert.Equal(t, ContentPageReturnPolicy, p.Slug)
	assert.Nil(t, p.ContentHashes, "no checkout legal text")
}

// The version of the terms of use and of the privacy policy served in
// each language, as Django serves it.
func TestDecodeCheckoutLegalPages(t *testing.T) {
	terms := decodeFixture[ContentPage](t, "content_page_terms.json")
	privacy := decodeFixture[ContentPage](t, "content_page_privacy.json")

	assert.Equal(t, ContentPageTerms, terms.Slug)
	assert.Equal(t, map[string]string{"el": termsHash,
		"en": "ad75777e36b9f7615e155e316e084d97a94e0d90366604d0a4df2a0d8cc9d062",
	}, terms.ContentHashes)
	assert.Equal(t, ContentPagePrivacy, privacy.Slug)
	assert.Equal(t, map[string]string{"el": privacyHash,
		"en": "62484dcedceda3595f999257dd8522e3849412b0b547e9d9474a3465f03091bf",
	}, privacy.ContentHashes)
}

// termsHash and privacyHash are the Greek versions the legal page
// fixtures serve (content_page_terms.json, content_page_privacy.json).
const (
	termsHash   = "87acd6709ce3df406d9024d6af16535f142500de4637e2613bd37caabf270aaa"
	privacyHash = "a8f1507101ea66e4d259140002fbf026a0d989531c01a50ca36594a2680ca647"
)

func TestDecodeTenantAvailableLocales(t *testing.T) {
	c := decodeFixture[TenantConfig](t, "tenant_resolve_demostore.json")

	assert.Equal(t, []string{"el", "en"}, c.ServedLocales())
	assert.True(t, c.Serves("en"))
	assert.False(t, c.Serves("de"))
}

func TestDecodeAIBudget(t *testing.T) {
	capped := decodeFixture[AIBudget](t, "tenant_ai_usage_budget.json")
	assert.Equal(t, int64(1234), capped.MonthTokens)
	require.NotNil(t, capped.MonthlyTokenBudget)
	assert.Equal(t, int64(50000), *capped.MonthlyTokenBudget)
	assert.False(t, capped.Exhausted)
	resets, err := capped.Resets()
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC), resets)

	unlimited := decodeFixture[AIBudget](t, "tenant_ai_usage_unlimited.json")
	assert.Equal(t, int64(1234), unlimited.MonthTokens)
	assert.Nil(t, unlimited.MonthlyTokenBudget)
	assert.False(t, unlimited.Exhausted)
}

// An order opened by its number decodes to what track_order shows, and
// an order opened by its uuid gives the same shape.
func TestDecodeOrderTracking(t *testing.T) {
	o := decodeFixture[OrderTracking](t, "order_lookup.json")

	assert.Equal(t, int64(684), o.ID)
	assert.Equal(t, "PROCESSING", o.Status)
	require.Len(t, o.Items, 1)
	assert.Equal(t, "PST-369773", o.Items[0].SKU)
	assert.Equal(t, "64.67", o.Items[0].TotalPrice.String())
	assert.Equal(t, "64.17", o.PricingBreakdown.GrandTotal.String())
	require.NotNil(t, o.TrackingDetails)
	assert.True(t, o.TrackingDetails.HasTracking)

	byUUID := decodeFixture[Order](t, "order_by_uuid.json")
	tracked := byUUID.Tracking()
	assert.Equal(t, o.ID, tracked.ID)
	assert.Equal(t, o.StatusDisplay, tracked.StatusDisplay)
	assert.Equal(t, o.PricingBreakdown, tracked.PricingBreakdown)
	assert.Equal(t, o.TrackingDetails, tracked.TrackingDetails)
	require.Len(t, tracked.Items, 1)
	assert.Equal(t, o.Items[0].SKU, tracked.Items[0].SKU)
}

// Django's Product.category is SET_NULL: a product whose category was
// deleted arrives with `"category":null` in the detail, every cart line and
// every order line, and must decode as "no category", never as category 0.
func TestDecodeProductWithoutCategory(t *testing.T) {
	uncategorised := func(name string) []byte {
		b := fixture(t, name)
		out := bytes.ReplaceAll(b, []byte(`"category":262`), []byte(`"category":null`))
		out = bytes.ReplaceAll(out, []byte(`"category":120`), []byte(`"category":null`))
		require.NotEqual(t, b, out, "the fixture names a category to clear")
		return out
	}
	decode := func(b []byte, out any) {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		require.NoError(t, dec.Decode(out))
	}

	var p ProductDetail
	decode(uncategorised("product_detail.json"), &p)
	assert.Nil(t, p.Category)
	assert.Equal(t, "464.68", p.EffectivePrice.String())

	var c Cart
	decode(uncategorised("cart_with_items.json"), &c)
	require.Len(t, c.Items, 1)
	assert.Nil(t, c.Items[0].Product.Category)
	assert.Equal(t, "929.36", c.TotalPrice.String())

	var o Order
	decode(uncategorised("order_by_uuid.json"), &o)
	require.Len(t, o.Items, 1)
	assert.Nil(t, o.Items[0].Product.Category)
	assert.Equal(t, "64.17", o.PricingBreakdown.GrandTotal.String())
}

func TestDecodeStaffActions(t *testing.T) {
	c := decodeFixture[StaffActionCatalogue](t, "staff_actions.json")

	assert.Equal(t, "73e657ef04d70b4f", c.Version)
	require.Len(t, c.Actions, 2)
	a := c.Actions[0]
	assert.Equal(t, "set_alert_level", a.Name)
	assert.Equal(t, ActionTierA, a.Tier)
	assert.Equal(t, "admin:test:write", a.Scope)
	assert.True(t, a.DestructiveHint)
	assert.True(t, a.IdempotentHint)
	assert.False(t, a.ReadOnlyHint)
	assert.JSONEq(t, `"object"`, string(a.InputSchema["type"]))
	assert.Contains(t, a.InputSchema, "$defs")

	r := c.Actions[1]
	assert.Equal(t, "list_posts", r.Name)
	assert.Equal(t, ActionTierA, r.Tier)
	assert.Equal(t, "admin:blog:read", r.Scope)
	assert.False(t, r.DestructiveHint)
	assert.True(t, r.IdempotentHint)
	assert.True(t, r.ReadOnlyHint)
	assert.JSONEq(t, `"object"`, string(r.InputSchema["type"]))
}

func TestDecodeStaffActionApplied(t *testing.T) {
	r := decodeFixture[StaffActionRun](t, "staff_action_applied.json")

	assert.Equal(t, ActionStateApplied, r.State)
	assert.Equal(t, "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c12", r.Change)
	assert.JSONEq(t, `2`, string(r.Result["lowStockThreshold"]))
}

func TestDecodeStaffActionProposed(t *testing.T) {
	r := decodeFixture[StaffActionRun](t, "staff_action_proposed.json")

	assert.Equal(t, ActionStateProposed, r.State)
	assert.Equal(t, "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c13", r.Change)
	assert.Equal(t, "2026-12-24T11:00:00+02:00", r.ExpiresAt)
	assert.Equal(t, "https://api.acme.test/admin/agent/agentchange/"+
		"019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c13/change/", r.AdminURL)
	assert.Nil(t, r.Result)
}

func TestDecodeStaffProposal(t *testing.T) {
	p := decodeFixture[StaffProposal](t, "staff_proposal.json")

	assert.Equal(t, StaffProposal{
		Action: "update_published_post", State: ActionStateApplied,
		Change:    "019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c13",
		ExpiresAt: "2026-12-24T11:00:00+02:00",
		AdminURL: "https://api.acme.test/admin/agent/agentchange/" +
			"019b1c2e-7a4f-7c3d-9e21-5b8a0d4f6c13/change/",
	}, p)
}

func TestDecodeStaffActionRead(t *testing.T) {
	r := decodeFixture[StaffActionRead](t, "staff_action_read.json")

	assert.Equal(t, "list_posts", r.Action)
	assert.JSONEq(t, `1`, string(r.Result["count"]))
	assert.Contains(t, string(r.Result["results"]), `"autumn-roast"`)
}

func TestDecodeStaffIssuerMetadata(t *testing.T) {
	m := decodeFixture[issuerMetadata](t, "staff_issuer_metadata.json")

	assert.Contains(t, m.ScopesSupported, "admin:orders:read")
	assert.Contains(t, m.ScopesSupported, "offline_access")
}

// A validation error's fields are each at its JSON pointer, nested where
// the serializer nests, with Django's code and message.
func TestAValidationErrorsFieldsAreReadAtTheirPaths(t *testing.T) {
	e := &APIError{Status: 400,
		Body: fixture(t, "staff_action_invalid.json")}

	var got []string
	for _, f := range e.FieldErrors() {
		got = append(got, f.Code+" "+f.Path)
		assert.NotEmpty(t, f.Message)
	}
	assert.Equal(t, []string{"invalid /alertWindow/startsAt",
		"min_value /level", "required /product"}, got)
	assert.Empty(t, (&APIError{Body: []byte(`{"detail":"x"}`)}).FieldErrors())
	whole := &APIError{Body: []byte(`{"fields":{"nonFieldErrors":` +
		`[{"message":"Pick one.","code":"invalid"}]}}`)}
	assert.Equal(t, []FieldError{{Code: "invalid", Message: "Pick one."}},
		whole.FieldErrors())
}

// All three hints are required: an action without one is a decode error,
// never a hint read as false.
func TestAnActionWithoutAHintIsNotDecoded(t *testing.T) {
	for _, missing := range []string{
		"destructiveHint", "idempotentHint", "readOnlyHint",
	} {
		entry := map[string]any{"name": "tag_product", "title": "t",
			"description": "d", "tier": "a", "scope": "admin:test:write",
			"destructiveHint": false, "idempotentHint": false,
			"readOnlyHint": false,
			"inputSchema":  map[string]any{"type": "object"}}
		delete(entry, missing)
		raw, err := json.Marshal(entry)
		require.NoError(t, err)
		var a StaffAction
		assert.ErrorContains(t, json.Unmarshal(raw, &a), "lacks "+missing)
	}
}
