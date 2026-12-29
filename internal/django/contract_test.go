package django

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The consumer contract is the OpenAPI document of what this gateway needs
// from Django: every endpoint it calls, the query parameters and body it
// sends, and only the response properties its DTOs read. The
// infrastructure deploy gate diffs it against a Django release's
// schema.yml (`oasdiff breaking --flatten-allof --severity-levels
// contract/oasdiff-levels.txt`), so a Django change that drops or loosens
// a field the gateway decodes is refused instead of silently zero-filled.
//
// It is generated from the DTO types below, never edited by hand:
//
//	go test ./internal/django -run TestDjangoConsumerContract -update

var update = flag.Bool("update", false, "rewrite "+contractFile)

const (
	contractFile = "../../contract/django-consumer.openapi.json"
	// djangoAPIPrefix is the API root DJANGO_BASE_URL points at; the
	// client's request paths are relative to it.
	djangoAPIPrefix = "/api/v1"
)

// contractCall is one Django call made by a Client method.
type contractCall struct {
	fn     string // the Client method making the call
	method string
	path   string // request.path: relative to djangoAPIPrefix, templated
	// status is the success status Django documents; 0 when it documents
	// none (the gateway then discards the body anyway).
	status  int
	query   []contractParam
	headers []contractParam
	// auth names the security schemes the call may carry, one of them per
	// call; empty: the call is anonymous, so Django must serve it to
	// anyone.
	auth []string
	body reflect.Type // nil: no request body
	out  reflect.Type // nil: response body discarded
	// names maps a Go type (generic arguments dropped) to the component
	// name Django's schema.yml gives that shape, so the contract and
	// schema.yml read alike. Types not named here are inlined.
	names map[string]string
	// responses, for a call Django answers in more than one shape,
	// declares each in place of status and out: the code decodes into
	// out, whose properties are those of the shapes together.
	responses []contractResponse
}

// contractResponse is one success status and the shape Django answers it
// with; names holds its component name.
type contractResponse struct {
	status int
	out    reflect.Type
}

// contractParam is a query or header parameter; required means the call
// sends it every time.
type contractParam struct {
	name     string
	required bool
}

// The security schemes of Django's OpenAPI document the gateway holds a
// credential for.
const (
	agentAuth      = "agentAuth"
	internalToken  = "internalToken"
	staffAgentAuth = "staffAgentAuth"
	staffTokenAuth = "staffTokenAuth"
)

// The two shapes of a store action's run (StaffActionRun), as Django
// declares them.
type staffActionApplied struct {
	Action string                     `json:"action"`
	Tier   string                     `json:"tier"`
	State  string                     `json:"state"`
	Change string                     `json:"change"`
	Result map[string]json.RawMessage `json:"result"`
}

type staffActionProposed struct {
	Action    string `json:"action"`
	Tier      string `json:"tier"`
	State     string `json:"state"`
	Change    string `json:"change"`
	ExpiresAt string `json:"expiresAt"`
	AdminURL  string `json:"adminUrl"`
}

// anyStaffToken marks the reads both staff surfaces make: /mcp/admin with an
// AI app's OAuth token, the page editor's assistant with its builder session
// (adminmcp.storeReads). Every other method that takes an Auth is given one
// kind only. The callers decide that, and no test reads them: look at them
// when adding a method or a caller.
var anyStaffToken = []string{staffAgentAuth, staffTokenAuth}

// securitySchemes declares each scheme as Django does.
var securitySchemes = map[string]map[string]any{
	agentAuth:      {"type": "http", "scheme": "bearer"},
	staffAgentAuth: {"type": "http", "scheme": "bearer"},
	staffTokenAuth: {
		"type": "apiKey", "in": "header", "name": "Authorization",
	},
	internalToken: {
		"type": "apiKey", "in": "header", "name": "X-Internal-Token",
	},
}

// credentialHeader is the request header a scheme's credential travels in.
func credentialHeader(scheme string) string {
	if name, ok := securitySchemes[scheme]["name"].(string); ok {
		return name
	}
	return "Authorization"
}

// anonymousWithCredential lists Client methods that send a credential to an
// endpoint Django serves to anyone, with what the credential adds.
var anonymousWithCredential = map[string]string{
	"ResolveTenant": "the internal token adds acpBearerToken and aiProfile",
}

// outsideOpenAPI lists Client methods calling Django endpoints that its
// OpenAPI document does not describe, with the reason.
var outsideOpenAPI = map[string]string{
	"Ping": "/health/live is the liveness probe, not part of the API schema",
	"StaffIssuerScopes": "the staff issuer's RFC 8414 metadata is " +
		"allauth's, at the host's root, outside the API schema",
}

var djangoContract = []contractCall{
	{
		fn: "ResolveTenant", method: http.MethodGet,
		path: "/tenant/resolve", status: http.StatusOK,
		query: []contractParam{{"domain", true}},
		out:   reflect.TypeFor[tenantResolve](),
		names: map[string]string{
			"tenantResolve": "TenantConfig",
			"StoreFeatures": "StoreFeatures",
		},
	},
	{
		fn: "AIUsage", method: http.MethodGet,
		path: "/tenant/ai-usage", status: http.StatusOK,
		auth:  []string{internalToken},
		query: []contractParam{{"schemaName", true}},
		out:   reflect.TypeFor[AIBudget](),
		names: map[string]string{"AIBudget": "AIBudget"},
	},
	{
		fn: "ReportAIUsage", method: http.MethodPost,
		path: "/tenant/ai-usage", status: http.StatusOK,
		auth: []string{internalToken},
		body: reflect.TypeFor[AIUsageReport](),
		out:  reflect.TypeFor[AIBudget](),
		names: map[string]string{
			"AIUsageReport": "AIUsageReportRequest",
			"AIBudget":      "AIBudget",
		},
	},
	{
		fn: "AgentMe", method: http.MethodGet,
		path: "/agent/me", status: http.StatusOK,
		auth:  []string{agentAuth},
		out:   reflect.TypeFor[AgentProfile](),
		names: map[string]string{"AgentProfile": "AgentProfile"},
	},
	{
		fn: "AgentOrders", method: http.MethodGet,
		path: "/agent/me/orders", status: http.StatusOK,
		auth:  []string{agentAuth},
		out:   reflect.TypeFor[[]AgentOrder](),
		names: map[string]string{"AgentOrder": "Order"},
	},
	{
		fn: "AgentLoyalty", method: http.MethodGet,
		path: "/agent/me/loyalty", status: http.StatusOK,
		auth:  []string{agentAuth},
		out:   reflect.TypeFor[AgentLoyalty](),
		names: map[string]string{"AgentLoyalty": "LoyaltySummary"},
	},
	{
		fn: "AgentFavourites", method: http.MethodGet,
		path: "/agent/me/favourites", status: http.StatusOK,
		auth:  []string{agentAuth},
		out:   reflect.TypeFor[[]AgentFavourite](),
		names: map[string]string{"AgentFavourite": "AgentFavourite"},
	},
	{
		fn: "StaffMe", method: http.MethodGet,
		path: "/agent/staff/me", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		out:  reflect.TypeFor[StaffProfile](),
		names: map[string]string{
			"StaffProfile": "StaffMe", "StaffScope": "StaffScope",
		},
	},
	{
		fn: "StaffOrders", method: http.MethodGet,
		path: "/agent/staff/orders", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		query: []contractParam{
			{"status", false}, {"paymentStatus", false},
			{"placedFrom", false}, {"placedTo", false},
			{"search", false}, {"limit", false},
		},
		out:   reflect.TypeFor[[]StaffOrder](),
		names: map[string]string{"StaffOrder": "StaffOrder"},
	},
	{
		fn: "StaffOrder", method: http.MethodGet,
		path: "/agent/staff/orders/{id}", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		out:  reflect.TypeFor[StaffOrderDetail](),
		names: map[string]string{
			"StaffOrderDetail": "StaffOrderDetail",
			"StaffOrderLine":   "StaffOrderLine",
		},
	},
	{
		fn: "StaffSales", method: http.MethodGet,
		path: "/agent/staff/sales", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		query: []contractParam{
			{"start", false}, {"end", false}, {"bucket", false},
		},
		out: reflect.TypeFor[StaffSalesReport](),
		names: map[string]string{
			"StaffSalesReport": "StaffSalesReport",
			"StaffSalesRow":    "StaffSalesRow",
		},
	},
	{
		fn: "StaffProfit", method: http.MethodGet,
		path: "/agent/staff/profit", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		query: []contractParam{
			{"start", false}, {"end", false}, {"bucket", false},
		},
		out: reflect.TypeFor[StaffProfitReport](),
		names: map[string]string{
			"StaffProfitReport": "StaffProfitReport",
			"StaffProfitRow":    "StaffProfitRow",
		},
	},
	{
		fn: "StaffProducts", method: http.MethodGet,
		path: "/agent/staff/products", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		query: []contractParam{
			{"search", false}, {"lowStock", false}, {"limit", false},
		},
		out:   reflect.TypeFor[[]StaffProduct](),
		names: map[string]string{"StaffProduct": "StaffProduct"},
	},
	{
		fn: "StaffCustomers", method: http.MethodGet,
		path: "/agent/staff/customers", status: http.StatusOK,
		auth:  []string{staffAgentAuth},
		query: []contractParam{{"search", false}, {"limit", false}},
		out:   reflect.TypeFor[[]StaffCustomer](),
		names: map[string]string{"StaffCustomer": "StaffCustomer"},
	},
	{
		fn: "StaffReviews", method: http.MethodGet,
		path: "/agent/staff/reviews", status: http.StatusOK,
		auth:  []string{staffAgentAuth},
		query: []contractParam{{"status", false}, {"limit", false}},
		out:   reflect.TypeFor[[]StaffReview](),
		names: map[string]string{"StaffReview": "StaffReview"},
	},
	{
		fn: "StaffActions", method: http.MethodGet,
		path: "/agent/staff/actions", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		out:  reflect.TypeFor[StaffActionCatalogue](),
		names: map[string]string{
			"StaffActionCatalogue": "StaffActionCatalogue",
			"StaffAction":          "StaffAction",
		},
	},
	{
		fn: "RunStaffAction", method: http.MethodPost,
		path: "/agent/staff/actions/{name}",
		auth: []string{staffAgentAuth},
		body: reflect.TypeFor[StaffActionArgs](),
		out:  reflect.TypeFor[StaffActionRun](),
		responses: []contractResponse{
			{http.StatusOK, reflect.TypeFor[staffActionApplied]()},
			{http.StatusAccepted, reflect.TypeFor[staffActionProposed]()},
		},
		names: map[string]string{
			"staffActionApplied":  "StaffActionResult",
			"staffActionProposed": "StaffActionProposal",
		},
	},
	{
		fn: "StaffProposal", method: http.MethodGet,
		path: "/agent/staff/proposals/{id}", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		out:  reflect.TypeFor[StaffProposal](),
		names: map[string]string{
			"StaffProposal": "StaffProposal",
		},
	},
	{
		fn: "ReadStaffAction", method: http.MethodPost,
		path: "/agent/staff/actions/{name}/read", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		body: reflect.TypeFor[StaffActionArgs](),
		out:  reflect.TypeFor[StaffActionRead](),
		names: map[string]string{
			"StaffActionRead": "StaffActionReadResult",
		},
	},
	{
		fn: "StaffMessages", method: http.MethodGet,
		path: "/agent/staff/messages", status: http.StatusOK,
		auth:  []string{staffAgentAuth},
		query: []contractParam{{"limit", false}},
		out:   reflect.TypeFor[[]StaffMessage](),
		names: map[string]string{"StaffMessage": "StaffMessage"},
	},
	{
		fn: "BuilderDocuments", method: http.MethodGet,
		path: "/builder/documents", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		query: []contractParam{
			{"kind", false}, {"page", false}, {"pageSize", false},
		},
		out: reflect.TypeFor[Page[BuilderDocumentSummary]](),
		names: map[string]string{
			"Page":                   "PaginatedDocumentListList",
			"BuilderDocumentSummary": "DocumentList",
		},
	},
	{
		fn: "BuilderDocument", method: http.MethodGet,
		path: "/builder/documents/{key}", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		out:  reflect.TypeFor[BuilderDocumentDetail](),
		names: map[string]string{
			"BuilderDocumentDetail": "DocumentDetail",
		},
	},
	{
		fn: "SaveBuilderDraft", method: http.MethodPut,
		path: "/builder/documents/{key}/draft", status: http.StatusOK,
		auth:    []string{staffAgentAuth},
		headers: []contractParam{{"If-Match", true}},
		body:    reflect.TypeFor[BuilderDraftWrite](),
		out:     reflect.TypeFor[BuilderDocumentDetail](),
		names: map[string]string{
			"BuilderDraftWrite":     "DraftWriteRequest",
			"BuilderDocumentDetail": "DocumentDetail",
		},
	},
	{
		fn: "BuilderVersions", method: http.MethodGet,
		path: "/builder/documents/{key}/versions", status: http.StatusOK,
		auth:  []string{staffAgentAuth},
		query: []contractParam{{"pageSize", false}},
		out:   reflect.TypeFor[Page[BuilderVersion]](),
		names: map[string]string{
			"Page":           "PaginatedVersionListList",
			"BuilderVersion": "VersionList",
		},
	},
	{
		fn: "RestoreBuilderVersion", method: http.MethodPost,
		path:    "/builder/documents/{key}/versions/{number}/restore",
		auth:    []string{staffAgentAuth},
		status:  http.StatusOK,
		headers: []contractParam{{"If-Match", true}},
		out:     reflect.TypeFor[BuilderDocumentDetail](),
		names: map[string]string{
			"BuilderDocumentDetail": "DocumentDetail",
		},
	},
	{
		fn: "BuilderCatalogue", method: http.MethodGet,
		path: "/builder/catalogue", status: http.StatusOK,
		auth: anyStaffToken,
		out:  reflect.TypeFor[BuilderCatalogue](),
		names: map[string]string{
			"BuilderCatalogue":          "BuilderCatalogue",
			"BuilderCatalogueLimits":    "CatalogueLimits",
			"BuilderCatalogueLanguages": "CatalogueLanguages",
		},
	},
	{
		fn: "BuilderPublishCheck", method: http.MethodPost,
		path: "/builder/publish/check", status: http.StatusOK,
		auth: []string{staffAgentAuth},
		body: reflect.TypeFor[BuilderPublishCheckRequest](),
		out:  reflect.TypeFor[BuilderPublishCheckResult](),
		names: map[string]string{
			"BuilderPublishCheckRequest": "PublishWriteRequest",
			"BuilderPublishCheckResult":  "PublishCheck",
			"BuilderProblem":             "PublishProblem",
		},
	},
	{
		fn: "BuilderLinkSearch", method: http.MethodGet,
		path: "/builder/link-search", status: http.StatusOK,
		auth: anyStaffToken,
		query: []contractParam{
			{"q", false}, {"kinds", false}, {"locale", false},
		},
		out: reflect.TypeFor[BuilderLinkSearchResult](),
		names: map[string]string{
			"BuilderLinkSearchResult": "LinkSearchResponse",
			"BuilderLinkSearchItem":   "LinkSearchResult",
		},
	},
	{
		fn: "BuilderMedia", method: http.MethodGet,
		path: "/builder/media", status: http.StatusOK,
		auth: anyStaffToken,
		query: []contractParam{
			{"search", false}, {"page", false}, {"pageSize", false},
		},
		out: reflect.TypeFor[Page[BuilderMediaAsset]](),
		names: map[string]string{
			"Page":              "PaginatedAssetList",
			"BuilderMediaAsset": "Asset",
		},
	},
	{
		fn: "CreateBuilderPreviewLink", method: http.MethodPost,
		path: "/builder/preview-links", status: http.StatusCreated,
		auth: []string{staffAgentAuth},
		body: reflect.TypeFor[BuilderPreviewLinkCreate](),
		out:  reflect.TypeFor[BuilderPreviewLinkCreated](),
		names: map[string]string{
			"BuilderPreviewLinkCreate":  "PreviewLinkWriteRequest",
			"BuilderPreviewLinkCreated": "PreviewLinkCreated",
		},
	},
	{
		fn: "BuilderStaffSession", method: http.MethodGet,
		path: "/builder/staff-session", status: http.StatusOK,
		auth: []string{staffTokenAuth},
		out:  reflect.TypeFor[BuilderStaffSession](),
		names: map[string]string{
			"BuilderStaffSession": "StaffSessionInfo",
			"BuilderSessionStaff": "StaffSessionStaff",
		},
	},
	{
		fn: "GetBrandGuide", method: http.MethodGet,
		path: "/builder/brand-guide", status: http.StatusOK,
		auth: anyStaffToken,
		out:  reflect.TypeFor[BuilderBrandGuide](),
		names: map[string]string{
			"BuilderBrandGuide":         "BrandGuide",
			"BuilderBrandGuideLanguage": "BrandGuideLanguageEntry",
		},
	},
	{
		fn: "BuilderBrainSearch", method: http.MethodGet,
		path: "/builder/brain/search", status: http.StatusOK,
		auth: anyStaffToken,
		query: []contractParam{
			{"q", true}, {"kinds", false}, {"locale", false}, {"limit", false},
		},
		out: reflect.TypeFor[BuilderBrainSearchResult](),
		names: map[string]string{
			"BuilderBrainSearchResult": "BrainSearchResponse",
			"BuilderBrainHit":          "BrainHit",
			"BuilderBrainRef":          "BrainRef",
		},
	},
	{
		fn: "BuilderBrainReviews", method: http.MethodGet,
		path: "/builder/brain/reviews", status: http.StatusOK,
		auth: anyStaffToken,
		query: []contractParam{
			{"product", false}, {"q", false}, {"locale", false},
		},
		out: reflect.TypeFor[BuilderBrainReviewSummary](),
		names: map[string]string{
			"BuilderBrainReviewSummary": "BrainReviewSummary",
			"BuilderBrainReviewExcerpt": "BrainReviewExcerpt",
			"BuilderBrainRef":           "BrainRef",
		},
	},
	{
		fn: "SearchProducts", method: http.MethodGet,
		path: "/search/product", status: http.StatusOK,
		query: []contractParam{
			{"query", true}, {"languageCode", false},
			{"categories", false}, {"priceMin", false},
			{"priceMax", false}, {"sort", false}, {"facets", false},
			{"limit", false}, {"offset", false},
		},
		out: reflect.TypeFor[SearchProductResponse](),
		names: map[string]string{
			"SearchProductResponse": "ProductMeiliSearchResponse",
		},
	},
	{
		fn: "Trending", method: http.MethodGet,
		path: "/search/trending", status: http.StatusOK,
		query: []contractParam{
			{"contentType", true}, {"languageCode", false},
			{"limit", false},
		},
		out: reflect.TypeFor[TrendingResponse](),
		names: map[string]string{
			"TrendingResponse": "TrendingSearchResponse",
		},
	},
	{
		fn: "GetProduct", method: http.MethodGet,
		path: "/product/{id}", status: http.StatusOK,
		out:   reflect.TypeFor[ProductDetail](),
		names: map[string]string{"ProductDetail": "ProductRetrieve"},
	},
	{
		fn: "GetProductVariants", method: http.MethodGet,
		path: "/product/{id}/variants", status: http.StatusOK,
		out: reflect.TypeFor[ProductVariants](),
		names: map[string]string{
			"ProductVariants": "ProductVariantsResponse",
			"ProductVariant":  "ProductVariant",
		},
	},
	{
		fn: "GetProductReviews", method: http.MethodGet,
		path: "/product/{id}/reviews", status: http.StatusOK,
		query: []contractParam{{"pageSize", false}},
		out:   reflect.TypeFor[Page[Review]](),
		names: map[string]string{
			"Page": "PaginatedProductReviewList", "Review": "ProductReview",
		},
	},
	{
		fn: "ListAllCategories", method: http.MethodGet,
		path: "/product/category/all", status: http.StatusOK,
		out:   reflect.TypeFor[[]Category](),
		names: map[string]string{"Category": "ProductCategory"},
	},
	{
		fn: "ListProductsPage", method: http.MethodGet,
		path: "/product/feed", status: http.StatusOK,
		query: []contractParam{{"page", true}, {"pageSize", true}},
		out:   reflect.TypeFor[Page[ProductFeed]](),
		names: map[string]string{
			"Page": "PaginatedProductFeedList", "ProductFeed": "ProductFeed",
		},
	},
	{
		fn: "PayWays", method: http.MethodGet,
		path: "/pay_way", status: http.StatusOK,
		query: []contractParam{
			{"pageSize", true}, {"shippingProviderCode", false},
			{"shippingKind", false},
		},
		out: reflect.TypeFor[Page[PayWay]](),
		names: map[string]string{
			"Page": "PaginatedPayWayList", "PayWay": "PayWay",
		},
	},
	{
		fn: "PayWayByID", method: http.MethodGet,
		path: "/pay_way/{id}", status: http.StatusOK,
		out:   reflect.TypeFor[PayWay](),
		names: map[string]string{"PayWay": "PayWay"},
	},
	{
		fn: "Regions", method: http.MethodGet,
		path:   "/region/{alpha}/get_regions_by_country_alpha_2",
		status: http.StatusOK,
		query:  []contractParam{{"shippable", false}},
		out:    reflect.TypeFor[[]Region](),
		names:  map[string]string{"Region": "Region"},
	},
	{
		fn: "GetCart", method: http.MethodGet,
		path: "/cart", status: http.StatusOK,
		out:   reflect.TypeFor[Cart](),
		names: map[string]string{"Cart": "CartDetail"},
	},
	{
		fn: "Quote", method: http.MethodPost,
		path: "/cart/quote", status: http.StatusOK,
		body: reflect.TypeFor[QuoteRequest](),
		out:  reflect.TypeFor[Quote](),
		names: map[string]string{
			"QuoteRequest":        "CartQuoteRequestRequest",
			"Quote":               "CartQuote",
			"QuoteLine":           "QuoteLine",
			"QuotePromotion":      "QuoteAppliedPromotion",
			"QuoteShippingOption": "QuoteShippingOption",
		},
	},
	{
		fn: "AddCartItem", method: http.MethodPost,
		path: "/cart/item", status: http.StatusCreated,
		body: reflect.TypeFor[cartItemCreate](),
		out:  reflect.TypeFor[CartItem](),
		names: map[string]string{
			"cartItemCreate": "CartItemCreateRequest",
			"Attribution":    "OrderAttributionInputRequest",
			"CartItem":       "CartItemDetail",
		},
	},
	{
		fn: "ReplaceCartLines", method: http.MethodPut,
		path: "/cart/item", status: http.StatusOK,
		body: reflect.TypeFor[cartList](),
		out:  reflect.TypeFor[cartServed](),
		names: map[string]string{
			"cartList":    "CartListRequest",
			"CartLine":    "CartListLineRequest",
			"Attribution": "OrderAttributionInputRequest",
			"cartServed":  "Cart",
		},
	},
	{
		fn: "UpdateCartItem", method: http.MethodPut,
		path: "/cart/item/{id}", status: http.StatusOK,
		body: reflect.TypeFor[cartItemUpdate](),
		out:  reflect.TypeFor[CartItem](),
		names: map[string]string{
			"cartItemUpdate": "CartItemUpdateRequest",
			"CartItem":       "CartItemDetail",
		},
	},
	{
		fn: "RemoveCartItem", method: http.MethodDelete,
		path: "/cart/item/{id}",
	},
	{
		fn: "ApplyCoupon", method: http.MethodPost,
		path: "/cart/coupon", status: http.StatusOK,
		body: reflect.TypeFor[couponApply](),
		out:  reflect.TypeFor[Cart](),
		names: map[string]string{
			"couponApply": "CouponApplyRequestRequest",
			"Cart":        "CartDetail",
		},
	},
	{
		fn: "RemoveCoupon", method: http.MethodDelete,
		path: "/cart/coupon", status: http.StatusOK,
		out:   reflect.TypeFor[Cart](),
		names: map[string]string{"Cart": "CartDetail"},
	},
	{
		fn: "ReserveStock", method: http.MethodPost,
		path: "/cart/reserve-stock", status: http.StatusOK,
		out: reflect.TypeFor[ReserveStockResult](),
		names: map[string]string{
			"ReserveStockResult": "ReserveStockResponse",
		},
	},
	{
		fn: "CreateProductAlert", method: http.MethodPost,
		path: "/product/alert", status: http.StatusCreated,
		body: reflect.TypeFor[productAlertCreate](),
		out:  reflect.TypeFor[ProductAlert](),
		names: map[string]string{
			"productAlertCreate": "ProductAlertRequest",
			"ProductAlert":       "ProductAlert",
		},
	},
	{
		fn: "PublicSettings", method: http.MethodGet,
		path: "/settings/public", status: http.StatusOK,
		out:   reflect.TypeFor[PublicSettings](),
		names: map[string]string{"PublicSettings": "PublicSettings"},
	},
	{
		fn: "ContentPage", method: http.MethodGet,
		path: "/content-page/{slug}", status: http.StatusOK,
		out:   reflect.TypeFor[ContentPage](),
		names: map[string]string{"ContentPage": "ContentPageDetail"},
	},
	{
		fn: "PlacedOrder", method: http.MethodGet,
		path: "/agent/internal/order/{uuid}", status: http.StatusOK,
		auth:  []string{internalToken},
		out:   reflect.TypeFor[Order](),
		names: map[string]string{"Order": "OrderDetail"},
	},
	{
		fn: "ChatBrandGuide", method: http.MethodGet,
		path: "/agent/internal/brand-guide", status: http.StatusOK,
		auth: []string{internalToken},
		out:  reflect.TypeFor[ChatBrandGuide](),
		names: map[string]string{
			"ChatBrandGuide":         "ChatBrandGuide",
			"ChatBrandGuideLanguage": "BrandGuidePublicLanguageEntry",
		},
	},
	{
		fn: "OrderByUUID", method: http.MethodGet,
		path: "/order/uuid/{uuid}", status: http.StatusOK,
		out:   reflect.TypeFor[Order](),
		names: map[string]string{"Order": "OrderDetail"},
	},
	{
		fn: "LookupOrder", method: http.MethodPost,
		path: "/order/lookup", status: http.StatusOK,
		body: reflect.TypeFor[orderLookup](),
		out:  reflect.TypeFor[OrderTracking](),
		names: map[string]string{
			"orderLookup":       "OrderLookupRequest",
			"OrderTracking":     "OrderTracking",
			"OrderTrackingItem": "OrderTrackingItem",
		},
	},
	{
		fn: "CreateOrder", method: http.MethodPost,
		path: "/order", status: http.StatusCreated,
		body: reflect.TypeFor[OrderCreate](),
		out:  reflect.TypeFor[Order](),
		names: map[string]string{
			"OrderCreate":   "OrderCreateFromCartRequest",
			"Attribution":   "OrderAttributionInputRequest",
			"ExpectedTotal": "ExpectedTotalRequest",
			"LegalDocument": "ShownLegalDocumentRequest",
			"Order":         "OrderDetail",
		},
	},
	{
		fn: "CreateOrderCheckoutSession", method: http.MethodPost,
		path:   "/order/{id}/create_checkout_session",
		status: http.StatusOK,
		query:  []contractParam{{"uuid", true}},
		body:   reflect.TypeFor[checkoutSessionCreate](),
		out:    reflect.TypeFor[CheckoutSessionResult](),
		names: map[string]string{
			"checkoutSessionCreate": "CreateCheckoutSessionRequestRequest",
			"CheckoutSessionResult": "CreateCheckoutSessionResponse",
		},
	},
	{
		fn: "ShippingOptions", method: http.MethodGet,
		path: "/shipping/options", status: http.StatusOK,
		query: []contractParam{
			{"countryCode", true}, {"orderValueAmount", false},
			{"currency", false}, {"weightGrams", false},
		},
		out:   reflect.TypeFor[[]ShippingOption](),
		names: map[string]string{"ShippingOption": "ShippingOption"},
	},
	{
		fn: "FreeShippingInfo", method: http.MethodGet,
		path: "/shipping/free-shipping-info", status: http.StatusOK,
		query: []contractParam{{"countryCode", true}},
		out:   reflect.TypeFor[FreeShippingInfo](),
		names: map[string]string{"FreeShippingInfo": "FreeShippingInfo"},
	},
	{
		fn: "AcsNearestStations", method: http.MethodGet,
		path: "/shipping/acs/stations/nearest", status: http.StatusOK,
		query: []contractParam{
			{"postalCode", true}, {"city", false}, {"countryCode", false},
		},
		out:   reflect.TypeFor[[]AcsStation](),
		names: map[string]string{"AcsStation": "AcsStation"},
	},
	{
		fn: "AcsStationByID", method: http.MethodGet,
		path: "/shipping/acs/stations", status: http.StatusOK,
		query: []contractParam{
			{"externalId", true}, {"branch", true}, {"countryCode", true},
		},
		out: reflect.TypeFor[Page[AcsStation]](),
		names: map[string]string{
			"Page": "PaginatedAcsStationList", "AcsStation": "AcsStation",
		},
	},
	{
		fn: "BoxNowLockerByID", method: http.MethodGet,
		path: "/shipping/boxnow/lockers", status: http.StatusOK,
		query: []contractParam{
			{"externalId", true}, {"countryCode", true},
		},
		out: reflect.TypeFor[Page[BoxNowCatalogueLocker]](),
		names: map[string]string{
			"Page":                  "PaginatedBoxNowLockerList",
			"BoxNowCatalogueLocker": "BoxNowLocker",
		},
	},
	{
		fn: "BoxNowNearestLocker", method: http.MethodPost,
		path: "/shipping/boxnow/lockers/nearest", status: http.StatusOK,
		body: reflect.TypeFor[BoxNowNearestRequest](),
		out:  reflect.TypeFor[BoxNowLocker](),
		names: map[string]string{
			"BoxNowNearestRequest": "BoxNowNearestLockerRequestRequest",
			"BoxNowLocker":         "BoxNowNearestLockerResponse",
		},
	},
}

func TestDjangoConsumerContract(t *testing.T) {
	got := buildContract(t)
	if *update {
		require.NoError(t, os.MkdirAll(filepath.Dir(contractFile), 0o755))
		require.NoError(t, os.WriteFile(contractFile, got, 0o600))
		return
	}
	want, err := os.ReadFile(contractFile)
	require.NoError(t, err, "missing contract: run with -update")
	if line, diff := firstDiff(want, got); diff != "" {
		t.Fatalf("%s is stale at line %d (a DTO or the call registry "+
			"changed):\n%s\nRegenerate it and commit the result:\n"+
			"\tgo test ./internal/django -run TestDjangoConsumerContract "+
			"-update", contractFile, line, diff)
	}
}

func firstDiff(want, got []byte) (int, string) {
	w := strings.Split(string(want), "\n")
	g := strings.Split(string(got), "\n")
	for i := range max(len(w), len(g)) {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return i + 1, fmt.Sprintf("\tcommitted: %q\n\tgenerated: %q",
				wl, gl)
		}
	}
	return 0, ""
}

var pathParam = regexp.MustCompile(`\{([^}]+)\}`)

func buildContract(t *testing.T) []byte {
	t.Helper()
	g := &schemaGen{
		t:          t,
		components: map[string]any{},
		owners:     map[string]reflect.Type{},
	}
	paths := map[string]map[string]any{}
	for _, c := range djangoContract {
		g.names = c.names
		op := map[string]any{"summary": "django.Client." + c.fn}

		var params []any
		for _, m := range pathParam.FindAllStringSubmatch(c.path, -1) {
			params = append(params, parameter(m[1], "path", true))
		}
		for _, q := range c.query {
			params = append(params, parameter(q.name, "query", q.required))
		}
		for _, h := range c.headers {
			params = append(params, parameter(h.name, "header", h.required))
		}
		if len(params) > 0 {
			op["parameters"] = params
		}

		if c.body != nil {
			op["requestBody"] = map[string]any{
				"required": true,
				"content":  jsonContent(g.topLevel(c.body)),
			}
		}

		answers := c.responses
		if answers == nil {
			answers = []contractResponse{{c.status, c.out}}
		}
		responses := map[string]any{}
		for _, a := range answers {
			resp := map[string]any{}
			key := "default"
			if a.status != 0 {
				key = strconv.Itoa(a.status)
				resp["description"] = http.StatusText(a.status)
			} else {
				resp["description"] = "Django documents no success " +
					"response; the gateway discards the body"
			}
			if a.out != nil {
				resp["content"] = jsonContent(g.topLevel(a.out))
			}
			responses[key] = resp
		}
		op["responses"] = responses

		if len(c.auth) > 0 {
			var security []any
			for _, scheme := range c.auth {
				security = append(security, map[string]any{scheme: []any{}})
			}
			op["security"] = security
		}

		path := djangoAPIPrefix + c.path
		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		method := strings.ToLower(c.method)
		require.NotContains(t, paths[path], method,
			"%s %s registered twice", c.method, c.path)
		paths[path][method] = op
	}

	doc := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":   "grooveshop-agent-gateway: Django API consumer contract",
			"version": "1.0.0",
			"description": "What the agent gateway calls on the Django API " +
				"and the response properties it reads. GENERATED by " +
				"TestDjangoConsumerContract (internal/django/" +
				"contract_test.go) from the Go DTOs; do not edit.",
		},
		"paths": paths,
		"components": map[string]any{
			"schemas": g.components, "securitySchemes": securitySchemes,
		},
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	require.NoError(t, err)
	return append(raw, '\n')
}

// parameter declares a query or path parameter. Its schema is a string:
// that is what goes on the wire, and Django's integer parameters accept
// it.
func parameter(name, in string, required bool) map[string]any {
	return map[string]any{
		"name":     name,
		"in":       in,
		"required": required,
		"schema":   map[string]any{"type": "string"},
	}
}

func jsonContent(schema map[string]any) map[string]any {
	return map[string]any{
		"application/json": map[string]any{"schema": schema},
	}
}

var (
	jsonNumberType = reflect.TypeFor[json.Number]()
	rawMessageType = reflect.TypeFor[json.RawMessage]()
)

// schemaGen derives OpenAPI schemas from DTO types. A property is
// required unless its field is a pointer, omitempty or tagged
// `contract:"optional"`, and nullable when its field is a pointer
// without omitempty or tagged `contract:"nullable"`. The tags record
// where Django's schema is looser than the Go type: decoding an absent
// field or a null into a value type leaves its zero value, which the
// tagged field's readers treat as "not set". The other tags:
//
//   - untyped: Django declares a oneOf union, which oasdiff reports as a
//     type change against any plain type; the contract asserts presence.
//   - undocumented: read, but missing from Django's OpenAPI document.
//   - format=<f>: the OpenAPI format Django declares for a sent value
//     (email, uri, double); oasdiff counts a format change as a type
//     change.
//   - pattern=<p>: the pattern Django declares for a sent value, which
//     the value always matches (a hash sent back as Django served it);
//     oasdiff refuses a pattern added to, or changed on, a request
//     property the contract declares without it.
//   - maxLength=<n>: the longest text Django takes, which the gateway
//     sends nothing past (lengths.go); oasdiff refuses a shorter one.
type schemaGen struct {
	t          *testing.T
	names      map[string]string
	components map[string]any
	owners     map[string]reflect.Type
}

// topLevel is a request or response body: its struct must be named after
// the Django component it maps to. A free-form object (a map, such as an
// action's arguments) has no component.
func (g *schemaGen) topLevel(t reflect.Type) map[string]any {
	elem := t
	for elem.Kind() == reflect.Slice {
		elem = elem.Elem()
	}
	if _, ok := g.names[goTypeName(elem)]; !ok && elem.Kind() != reflect.Map {
		g.t.Fatalf("%s: name its Django component in the registry", elem)
	}
	return g.schema(t)
}

func goTypeName(t reflect.Type) string {
	name, _, _ := strings.Cut(t.Name(), "[")
	return name
}

func (g *schemaGen) schema(t reflect.Type) map[string]any {
	switch t {
	case jsonNumberType:
		return map[string]any{"type": "number"}
	case rawMessageType:
		// Forwarded verbatim: the gateway reads none of its members.
		return map[string]any{}
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32,
		reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16,
		reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": g.schema(t.Elem())}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			g.t.Fatalf("%s: JSON object keys must be strings", t)
		}
		return map[string]any{
			"type":                 "object",
			"additionalProperties": g.schema(t.Elem()),
		}
	case reflect.Pointer:
		// Nullability is the field's (see fields).
		return g.schema(t.Elem())
	case reflect.Struct:
		if name, ok := g.names[goTypeName(t)]; ok {
			return g.ref(name, t)
		}
		return g.object(t)
	default:
		g.t.Fatalf("%s: no OpenAPI mapping for kind %s", t, t.Kind())
		return nil
	}
}

func (g *schemaGen) nullable(t reflect.Type, s map[string]any) {
	if _, isRef := s["$ref"]; isRef {
		// OpenAPI 3.0 ignores siblings of $ref.
		g.t.Fatalf("%s: a nullable field cannot be a named component", t)
	}
	s["nullable"] = true
}

func (g *schemaGen) ref(name string, t reflect.Type) map[string]any {
	if owner, seen := g.owners[name]; seen {
		if owner != t {
			g.t.Fatalf("component %s maps to both %s and %s", name, owner, t)
		}
	} else {
		g.owners[name] = t
		g.components[name] = g.object(t)
	}
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func (g *schemaGen) object(t reflect.Type) map[string]any {
	props := map[string]any{}
	var required []string
	g.fields(t, props, &required)
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		slices.Sort(required)
		s["required"] = required
	}
	return s
}

func (g *schemaGen) fields(
	t reflect.Type, props map[string]any, required *[]string,
) {
	for f := range t.Fields() {
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			g.fields(f.Type, props, required)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			g.t.Fatalf("%s.%s: decoded fields need a json tag", t, f.Name)
		}

		pointer := f.Type.Kind() == reflect.Pointer
		omitempty := slices.Contains(strings.Split(opts, ","), "omitempty")
		optional := pointer || omitempty
		// A pointer that is omitted when nil is never sent as null.
		nullable := pointer && !omitempty
		untyped, undocumented := false, false
		format, pattern := "", ""
		if ct := f.Tag.Get("contract"); ct != "" {
			for v := range strings.SplitSeq(ct, ",") {
				if fv, ok := strings.CutPrefix(v, "format="); ok {
					format = fv
					continue
				}
				if pv, ok := strings.CutPrefix(v, "pattern="); ok {
					pattern = pv
					continue
				}
				if strings.HasPrefix(v, "maxLength=") {
					continue // read below, as the client reads it
				}
				switch v {
				case "optional":
					optional = true
				case "nullable":
					nullable = true
				case "untyped":
					untyped = true
				case "undocumented":
					undocumented = true
				default:
					g.t.Fatalf("%s.%s: unknown contract tag %q",
						t, f.Name, v)
				}
			}
		}
		if undocumented {
			// oasdiff could only ever report it removed.
			continue
		}

		s := map[string]any{}
		if !untyped {
			s = g.schema(f.Type)
		}
		if format != "" {
			if _, scalar := s["type"].(string); !scalar ||
				s["type"] == "object" || s["type"] == "array" {
				g.t.Fatalf("%s.%s: format=%s needs a scalar field",
					t, f.Name, format)
			}
			s["format"] = format
		}
		if pattern != "" {
			if s["type"] != "string" {
				g.t.Fatalf("%s.%s: pattern=%s needs a string field",
					t, f.Name, pattern)
			}
			s["pattern"] = pattern
		}
		if most, ok := maxLength(f); ok {
			s["maxLength"] = most
		}
		if nullable {
			g.nullable(f.Type, s)
		}
		props[name] = s
		if !optional {
			*required = append(*required, name)
		}
	}
}

// TestDjangoContractCoversEveryCall keeps the registry honest: every
// Django call a Client method makes must be registered with the same
// method, path, query parameters and body/response types the code uses,
// so a new call cannot ship without its contract. The credential counts
// too: the contract check refuses a Django that stops accepting the one sent
// or, from oasdiff 1.34 on, starts to ask for one on an endpoint called
// without.
func TestDjangoContractCoversEveryCall(t *testing.T) {
	observed := observeClientCalls(t)

	registered := map[string]bool{}
	for _, c := range djangoContract {
		registered[c.fn] = true
		obs, ok := observed[c.fn]
		if !assert.Truef(t, ok, "registry entry %s: Client.%s makes no "+
			"Django call", c.path, c.fn) {
			continue
		}
		want := observedCall{
			method:      c.method,
			path:        c.path,
			body:        goTypeString(c.body),
			out:         goTypeString(c.out),
			query:       map[string]bool{},
			headers:     map[string]bool{},
			credentials: map[string]bool{},
			takesAuth:   obs.takesAuth,
		}
		for _, q := range c.query {
			want.query[q.name] = q.required
		}
		for _, h := range c.headers {
			want.headers[h.name] = h.required
		}
		for _, scheme := range c.auth {
			want.credentials[credentialHeader(scheme)] = true
			if obs.takesAuth {
				assert.Containsf(t, anyStaffToken, scheme, "Client.%s takes "+
					"an Auth, which is a staff credential", c.fn)
			} else {
				assert.NotEqualf(t, staffTokenAuth, scheme, "Client.%s takes "+
					"no Auth, so it cannot send a builder session", c.fn)
			}
		}
		if obs.credentials["Authorization"] && !obs.takesAuth {
			assert.Lenf(t, c.auth, 1, "Client.%s sends one kind of bearer", c.fn)
		}
		if reason, ok := anonymousWithCredential[c.fn]; ok {
			assert.Emptyf(t, c.auth, "Client.%s: %s", c.fn, reason)
			assert.NotEmptyf(t, obs.credentials, "Client.%s sends no "+
				"credential: drop it from anonymousWithCredential", c.fn)
			want.credentials = obs.credentials
		}
		assert.Equalf(t, want, obs, "Client.%s: registry entry differs "+
			"from the call in the code", c.fn)
		if c.responses != nil {
			var declared []string
			for _, a := range c.responses {
				declared = append(declared, jsonNames(a.out)...)
			}
			slices.Sort(declared)
			decoded := jsonNames(c.out)
			slices.Sort(decoded)
			assert.Equalf(t, decoded, slices.Compact(declared), "Client.%s: "+
				"the declared responses differ from what it decodes", c.fn)
		}
	}
	for fn, reason := range outsideOpenAPI {
		assert.Containsf(t, observed, fn, "outsideOpenAPI: %s", reason)
		assert.Falsef(t, registered[fn], "%s is both registered and "+
			"outside the OpenAPI document", fn)
	}
	for fn, obs := range observed {
		_, outside := outsideOpenAPI[fn]
		assert.Truef(t, registered[fn] || outside, "Client.%s calls %s "+
			"%s but is not in djangoContract: register it so the "+
			"consumer contract covers it", fn, obs.method, obs.path)
	}
}

// jsonNames are the JSON property names of the struct t.
func jsonNames(t reflect.Type) []string {
	var names []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		names = append(names, name)
	}
	return names
}

// goTypeString renders t as Go source in this package would spell it.
func goTypeString(t reflect.Type) string {
	if t == nil {
		return ""
	}
	pkg := reflect.TypeFor[Client]().PkgPath()
	s := strings.ReplaceAll(t.String(), pkg+".", "")
	return strings.ReplaceAll(s, "django.", "")
}
