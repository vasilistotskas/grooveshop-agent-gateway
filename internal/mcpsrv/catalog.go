package mcpsrv

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/money"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
)

// Price is the unit price every product-shaped tool result carries.
// Prices are decimal strings, VAT-inclusive. A reduction is stated only as
// upstream announces it (EU Omnibus: against the lowest price of the 30
// days before it began), never derived here.
type Price struct {
	EffectivePrice           string `json:"effectivePrice,omitempty" jsonschema:"VAT-inclusive unit price the shopper pays now, automatic promotions included; absent while the store is re-pricing the product"`
	PriorPrice               string `json:"priorPrice,omitempty" jsonschema:"present only for an announced reduction: the lowest price of the 30 days before it began, the only previous price that may be quoted"`
	AnnouncedDiscountPercent string `json:"announcedDiscountPercent,omitempty" jsonschema:"percent off priorPrice, present only with it"`
	Currency                 string `json:"currency"`
	PricePerUnit             string `json:"pricePerUnit,omitempty" jsonschema:"the VAT-inclusive price of one kilogram, litre or other unit, and the one at priorPrice; say it whenever you say the price"`
}

// ProductSummary is the compact product shape shared by search results and
// variant listings.
type ProductSummary struct {
	ID          int64  `json:"id" jsonschema:"product id for get_product"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Price
	Stock    int    `json:"stock"`
	InStock  bool   `json:"inStock"`
	Rating   string `json:"rating,omitempty"`
	URL      string `json:"url"`
	ImageURL string `json:"imageUrl,omitempty"`
}

// priceOf copies upstream pricing verbatim: an absent prior price means no
// reduction may be announced, whatever the merchant's markdown.
func priceOf(p django.Pricing, currency string) Price {
	out := Price{
		EffectivePrice: p.EffectivePrice.String(),
		Currency:       currency,
		PricePerUnit:   pricePerUnitOf(p.PricePerUnit, currency),
	}
	if p.PriorPrice != "" {
		out.PriorPrice = p.PriorPrice.String()
		out.AnnouncedDiscountPercent = p.AnnouncedDiscountPercent.String()
	}
	return out
}

// perUnitWords spells Django's reference units that are abbreviations;
// wash, dose and piece are words already.
var perUnitWords = map[string]string{
	django.UnitKilogram:    "kilogram",
	django.UnitLitre:       "litre",
	django.UnitMetre:       "metre",
	django.UnitSquareMetre: "square metre",
	django.UnitCubicMetre:  "cubic metre",
}

// pricePerUnitOf words Django's price per unit, "8.67 EUR per litre",
// with the one at the prior price where there is one. It is empty for a
// product without a net quantity.
func pricePerUnitOf(p *django.PricePerUnit, currency string) string {
	if p == nil {
		return ""
	}
	per := cmp.Or(perUnitWords[p.Per], p.Per)
	worded := func(amount json.Number) string {
		// Two decimals, as a price per unit is written (Django sends
		// 8.0). One that is absent or does not read is left out, never
		// said as 0.00: Django sends none under half a cent.
		minor, err := money.MinorUnits(amount.String())
		if err != nil || minor <= 0 {
			return ""
		}
		return fmt.Sprintf("%s %s per %s", money.Format(minor), currency, per)
	}
	out := worded(p.Amount)
	if prior := worded(p.PriorAmount); out != "" && prior != "" {
		out += " (at priorPrice: " + prior + ")"
	}
	return out
}

// searchSorts are the search sort values this tool offers, all accepted
// by Django; the jsonschema tag on SearchProductsIn.Sort lists the same.
var searchSorts = []string{
	"effectivePrice", "-effectivePrice", "likesCount", "-likesCount",
	"viewCount", "-viewCount", "createdAt", "-createdAt",
}

type SearchProductsIn struct {
	Query      string  `json:"query" jsonschema:"free-text search, Greek or English"`
	Categories []int64 `json:"categories,omitempty" jsonschema:"category ids from list_categories"`
	PriceMin   string  `json:"priceMin,omitempty" jsonschema:"minimum VAT-inclusive price, decimal string"`
	PriceMax   string  `json:"priceMax,omitempty" jsonschema:"maximum VAT-inclusive price, decimal string"`
	Sort       string  `json:"sort,omitempty" jsonschema:"one of effectivePrice,-effectivePrice,likesCount,-likesCount,viewCount,-viewCount,createdAt,-createdAt"`
	Limit      int     `json:"limit,omitempty" jsonschema:"max results, default 10, cap 20"`
	Offset     int     `json:"offset,omitempty"`
}

type SearchProductsOut struct {
	TotalHits int64            `json:"totalHits"`
	Products  []ProductSummary `json:"products"`
}

func (h *handlers) searchProducts(
	ctx context.Context, _ *mcp.CallToolRequest, in SearchProductsIn,
) (*mcp.CallToolResult, SearchProductsOut, error) {
	var out SearchProductsOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if in.Query == "" {
		return nil, out, errors.New("query is required")
	}
	if in.Sort != "" && !slices.Contains(searchSorts, in.Sort) {
		return nil, out, fmt.Errorf("sort must be one of %s",
			strings.Join(searchSorts, ", "))
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 20 {
		limit = 20
	}

	res, err := h.deps.Django.SearchProducts(ctx, t.Domain, django.SearchParams{
		Query:        in.Query,
		LanguageCode: lang,
		Categories:   in.Categories,
		PriceMin:     in.PriceMin,
		PriceMax:     in.PriceMax,
		Sort:         in.Sort,
		Limit:        limit,
		Offset:       in.Offset,
	})
	if err != nil {
		return nil, out, upstreamErr(err, "search is unavailable right now")
	}

	out.TotalHits = res.EstimatedTotalHits
	out.Products = make([]ProductSummary, 0, len(res.Results))
	for _, hit := range res.Results {
		s := ProductSummary{
			// Search hits are translation rows; Master is the product id.
			ID:          hit.Master,
			Name:        hit.Name,
			Description: truncate(hit.Description, 200),
			Price:       priceOf(hit.Pricing, t.DefaultCurrency),
			Stock:       hit.Stock,
			InStock:     hit.Stock > 0,
			Rating:      ratingOf(t, hit.ReviewAverage),
			URL:         h.linksFor(ctx, t).Product(hit.Master, hit.Slug),
			ImageURL:    h.imageURL(t, hit.MainImagePath),
		}
		out.Products = append(out.Products, s)
	}

	return textResult(
		"Found %d of %d matching products for %q. Prices are "+
			"VAT-inclusive %s. Quote a previous price or discount only "+
			"where priorPrice is given. Use get_product with a product "+
			"id for full details.",
		len(out.Products), out.TotalHits, in.Query, t.DefaultCurrency,
	), out, nil
}

type GetProductIn struct {
	ProductID int64 `json:"productId" jsonschema:"product id from search_products or a product URL"`
}

type GetProductOut struct {
	ProductSummary
	VatPercent          string           `json:"vatPercent"`
	ReviewCount         *int             `json:"reviewCount,omitempty" jsonschema:"absent when the store has reviews off"`
	Brand               string           `json:"brand,omitempty"`
	PriceAlertAvailable bool             `json:"priceAlertAvailable"`
	Variants            []ProductSummary `json:"variants,omitempty"`
}

func (h *handlers) getProduct(
	ctx context.Context, _ *mcp.CallToolRequest, in GetProductIn,
) (*mcp.CallToolResult, GetProductOut, error) {
	var out GetProductOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if in.ProductID <= 0 {
		return nil, out, errors.New("productId is required")
	}

	p, err := h.deps.Django.GetProduct(ctx, t.Domain, lang, in.ProductID)
	if err != nil {
		return nil, out, upstreamErr(err, fmt.Sprintf(
			"product %d was not found; find products with search_products",
			in.ProductID))
	}

	tr := django.Localized(p.Translations, lang)
	out.ProductSummary = ProductSummary{
		ID:          p.ID,
		Name:        tr.Name,
		Description: truncate(tr.Description, 600),
		Price:       priceOf(p.Pricing, t.DefaultCurrency),
		Stock:       p.Stock,
		InStock:     p.Stock > 0 && p.Active,
		Rating:      ratingOf(t, p.ReviewAverage),
		URL:         h.linksFor(ctx, t).Product(p.ID, p.Slug),
		ImageURL:    h.imageURL(t, p.MainImagePath),
	}
	out.VatPercent = num(p.VatPercent)
	if t.Features.ProductReviews {
		out.ReviewCount = &p.ReviewCount
	}
	if p.BrandName != nil {
		out.Brand = *p.BrandName
	}
	out.PriceAlertAvailable = p.PriceDropAlertsEnabled

	variants, err := h.deps.Django.GetProductVariants(
		ctx, t.Domain, lang, in.ProductID)
	if err == nil {
		for _, v := range variants.Variants {
			if v.ID == p.ID {
				continue
			}
			vtr := django.Localized(v.Translations, lang)
			vs := ProductSummary{
				ID:       v.ID,
				Name:     vtr.Name,
				Price:    priceOf(v.Pricing, t.DefaultCurrency),
				Stock:    v.Stock,
				InStock:  v.Stock > 0 && v.Active,
				URL:      h.linksFor(ctx, t).Product(v.ID, v.Slug),
				ImageURL: h.imageURL(t, v.MainImagePath),
			}
			out.Variants = append(out.Variants, vs)
		}
	}

	return textResult(
		"%s — %s, %s (%d units).%s %s",
		out.Name, priceNote(&out.Price), stockNote(out.InStock), out.Stock,
		ratingNote(t, out.Rating, p.ReviewCount), out.URL,
	), out, nil
}

// ratingOf is a product's average review rating, on Django's 1–10 scale,
// or empty for a store that switched reviews off: its reviews are not
// served, so neither is a number made of them.
func ratingOf(t *tenant.Tenant, average json.Number) string {
	if !t.Features.ProductReviews {
		return ""
	}
	return num(average)
}

// ratingNote is the rating sentence of a product's text, empty for a
// store with reviews off.
func ratingNote(t *tenant.Tenant, rating string, count int) string {
	if !t.Features.ProductReviews {
		return ""
	}
	return fmt.Sprintf(" Rated %s/10 from %d reviews.", rating, count)
}

func stockNote(inStock bool) string {
	if inStock {
		return "in stock"
	}
	return "OUT OF STOCK"
}

// priceNote words the price for the tool's text result; the reduction
// sentence exists only when upstream announced one.
func priceNote(s *Price) string {
	if s.EffectivePrice == "" {
		return "price being updated, see the product page"
	}
	note := fmt.Sprintf("%s %s (VAT included)", s.EffectivePrice, s.Currency)
	if s.PriorPrice != "" {
		note += fmt.Sprintf(", %s%% off %s %s, its lowest price in the "+
			"30 days before the reduction", s.AnnouncedDiscountPercent,
			s.PriorPrice, s.Currency)
	}
	if s.PricePerUnit != "" {
		note += "; " + s.PricePerUnit
	}
	return note
}

// CategoryOut is deliberately flat: recursive types cannot carry an MCP
// output schema, and agents navigate parentId/level just as well.
type CategoryOut struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	ParentID *int64 `json:"parentId,omitempty" jsonschema:"absent on top-level categories"`
	Level    int    `json:"level"`
}

type ListCategoriesOut struct {
	Categories []CategoryOut `json:"categories"`
}

func (h *handlers) listCategories(
	ctx context.Context, _ *mcp.CallToolRequest, _ struct{},
) (*mcp.CallToolResult, ListCategoriesOut, error) {
	var out ListCategoriesOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)

	cats, err := h.deps.Django.ListAllCategories(ctx, t.Domain, lang)
	if err != nil {
		return nil, out, upstreamErr(err, "categories are unavailable")
	}

	topLevel := 0
	out.Categories = make([]CategoryOut, 0, len(cats))
	for _, c := range cats {
		if !c.Active {
			continue
		}
		if c.Parent == nil {
			topLevel++
		}
		out.Categories = append(out.Categories, CategoryOut{
			ID:       c.ID,
			Name:     django.Localized(c.Translations, lang).Name,
			ParentID: c.Parent,
			Level:    c.Level,
		})
	}
	return textResult(
		"The store has %d categories (%d top-level; children reference "+
			"their parentId). Pass category ids to search_products to "+
			"narrow results.",
		len(out.Categories), topLevel,
	), out, nil
}

type TrendingIn struct {
	Limit int `json:"limit,omitempty" jsonschema:"max queries, default 8, cap 20"`
}

type TrendingOut struct {
	WindowHours int             `json:"windowHours"`
	Queries     []TrendingQuery `json:"queries"`
}

type TrendingQuery struct {
	Query string `json:"query"`
	Count int    `json:"count"`
}

func (h *handlers) getTrendingSearches(
	ctx context.Context, _ *mcp.CallToolRequest, in TrendingIn,
) (*mcp.CallToolResult, TrendingOut, error) {
	var out TrendingOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)

	res, err := h.deps.Django.Trending(ctx, t.Domain, lang, in.Limit)
	if err != nil {
		return nil, out, upstreamErr(err, "trending searches are unavailable")
	}
	out.WindowHours = res.WindowHours
	out.Queries = make([]TrendingQuery, 0, len(res.Results))
	for _, q := range res.Results {
		out.Queries = append(out.Queries, TrendingQuery{q.Query, q.Count})
	}
	return textResult(
		"%d trending search queries over the last %d hours.",
		len(out.Queries), out.WindowHours,
	), out, nil
}

type ReviewsIn struct {
	ProductID int64 `json:"productId"`
	Limit     int   `json:"limit,omitempty" jsonschema:"max reviews, default 5, cap 20"`
}

type ReviewsOut struct {
	Average string      `json:"average"`
	Count   int64       `json:"count"`
	Reviews []ReviewOut `json:"reviews"`
}

// reviewCommentMax bounds a review's comment in a tool result, in runes.
// A shopper wrote it and the store sets no length on it; whole, one long
// review would go into every chat turn that reads the product's reviews.
const reviewCommentMax = 600

// ReviewOut is one review, with what its reviewer typed (their name and
// the comment) marked untrusted: the chat reads it into a model that
// holds cart tools.
type ReviewOut struct {
	Reviewer         *mcptool.Untrusted `json:"reviewer,omitempty"`
	Rating           int                `json:"rating"`
	VerifiedPurchase bool               `json:"verifiedPurchase"`
	Comment          *mcptool.Untrusted `json:"comment,omitempty"`
	Date             string             `json:"date"`
}

// reviewSource is the Untrusted source of what a reviewer typed.
const reviewSource = "customer"

func (h *handlers) getProductReviews(
	ctx context.Context, _ *mcp.CallToolRequest, in ReviewsIn,
) (*mcp.CallToolResult, ReviewsOut, error) {
	var out ReviewsOut
	t, err := h.tenantFor(ctx)
	if err != nil {
		return nil, out, err
	}
	lang := django.Language(ctx, t.TenantConfig)
	if in.ProductID <= 0 {
		return nil, out, errors.New("productId is required")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}

	p, err := h.deps.Django.GetProduct(ctx, t.Domain, lang, in.ProductID)
	if err != nil {
		return nil, out, upstreamErr(err, fmt.Sprintf(
			"product %d was not found", in.ProductID))
	}
	page, err := h.deps.Django.GetProductReviews(
		ctx, t.Domain, lang, in.ProductID, limit)
	if err != nil {
		return nil, out, upstreamErr(err, "reviews are unavailable")
	}

	out.Average = num(p.ReviewAverage)
	out.Count = page.Count
	out.Reviews = make([]ReviewOut, 0, len(page.Results))
	for _, r := range page.Results {
		// Only rating, comment and first name leave the gateway — the
		// upstream payload carries reviewer PII that must not propagate.
		out.Reviews = append(out.Reviews, ReviewOut{
			Reviewer: mcptool.MarkUntrusted(reviewSource, r.User.FirstName),
			Rating:   r.Rate,
			// Only Django's word makes a review verified.
			VerifiedPurchase: r.IsVerifiedPurchase,
			Comment: mcptool.MarkUntrusted(reviewSource, truncate(
				django.Localized(r.Translations, lang).Comment,
				reviewCommentMax)),
			Date: r.CreatedAt,
		})
	}
	return textResult(
		"Rated %s/10 across %d reviews; showing %d.",
		out.Average, out.Count, len(out.Reviews),
	), out, nil
}
