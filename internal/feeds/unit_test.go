package feeds

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

// feedPageItems are the items of the recorded /product/feed page.
func feedPageItems(t *testing.T, ctx *feedContext) []*feedItem {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(
		"..", "..", "testdata", "fixtures", "django", "product_feed.json"))
	require.NoError(t, err)
	var page django.Page[django.ProductFeed]
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	require.NoError(t, dec.Decode(&page))
	items := make([]*feedItem, 0, len(page.Results))
	for _, p := range page.Results {
		it, err := newFeedItem(&p, ctx)
		require.NoError(t, err)
		require.NotNil(t, it, p.Slug)
		items = append(items, it)
	}
	return items
}

// unitLines are each item's unit pricing lines, in document order.
func unitLines(doc []byte) [][]string {
	var items [][]string
	for _, item := range strings.Split(string(doc), "<item>")[1:] {
		var lines []string
		for line := range strings.Lines(item) {
			if strings.Contains(line, "unit_pric") {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		items = append(items, lines)
	}
	return items
}

// Each feed states a net quantity its own way, from a recorded Django page:
// 750 ml, 1.5 kg, 40 pieces, 0.018 m³, 40 washes and a product without
// one. Google takes the measures, Meta and TikTok's document Django's price
// per unit, and neither has a wash.
func TestUnitPricingPerFeed(t *testing.T) {
	ctx := testFeedContext()
	items := feedPageItems(t, ctx)

	google := func(measure, base string) []string {
		return []string{
			"<g:unit_pricing_measure>" + measure + "</g:unit_pricing_measure>",
			"<g:unit_pricing_base_measure>" + base +
				"</g:unit_pricing_base_measure>",
		}
	}
	assert.Equal(t, [][]string{
		google("750ml", "1l"),
		google("1.5kg", "1kg"),
		google("40ct", "1ct"),
		google("18l", "1cbm"),
		nil,
		nil,
	}, unitLines(rssDocumentBy(t, newGoogleWriter, ctx, items...)))

	meta := func(value, unit string) []string {
		return []string{"<unit_price><value>" + value +
			"</value><currency>EUR</currency><unit>" + unit +
			"</unit></unit_price>"}
	}
	assert.Equal(t, [][]string{
		meta("8.00", "l"),
		meta("4.00", "kg"),
		meta("0.25", "ct"),
		meta("500.00", "cbm"),
		nil,
		nil,
	}, unitLines(rssDocument(t, ctx, items...)))

	var feed struct {
		Products []struct {
			Variants []struct {
				UnitPrice json.RawMessage `json:"unit_price"`
			} `json:"variants"`
		} `json:"products"`
	}
	doc := acpDocument(t, items...)
	require.NoError(t, json.Unmarshal(doc, &feed))
	require.Len(t, feed.Products, len(items))
	var acp []string
	for _, p := range feed.Products {
		acp = append(acp, string(p.Variants[0].UnitPrice))
	}
	unitPrice := func(amount, value, unit, per string) string {
		return `{"amount":` + amount + `,"currency":"EUR","measure":` +
			`{"value":` + value + `,"unit":"` + unit + `"},` +
			`"reference":{"value":1,"unit":"` + per + `"}}`
	}
	assert.Equal(t, []string{
		unitPrice("800", "750.0", "ml", "l"),
		unitPrice("400", "1.5", "kg", "kg"),
		unitPrice("25", "40.0", "piece", "piece"),
		unitPrice("50000", "0.018", "m3", "m3"),
		unitPrice("30", "40.0", "wash", "wash"),
		"",
	}, acp)

	var whole struct {
		Products []any `json:"products"`
	}
	require.NoError(t, json.Unmarshal(doc, &whole))
	for _, p := range whole.Products {
		require.NoError(t, validateACP(t, "Product", p))
	}
}

// Meta asks for a positive price per unit, so a free product states none.
func TestUnitPriceLeftOutOfMetaAtZero(t *testing.T) {
	p := fixtureProducts()[0]
	p.EffectivePrice = "0.0"
	p.PricePerUnit = &django.PricePerUnit{
		Amount: "0.0", Per: django.UnitLitre,
		Quantity: "1.0", Unit: django.UnitLitre,
	}
	ctx := testFeedContext()
	it, err := newFeedItem(&p, ctx)
	require.NoError(t, err)
	assert.Equal(t, [][]string{nil}, unitLines(rssDocument(t, ctx, it)))
}

// Google takes two decimals at most, so a third one goes out in the
// smaller unit.
func TestGoogleMeasure(t *testing.T) {
	for _, tc := range []struct {
		quantity, unit, want string
	}{
		{"500.0", "g", "500g"},
		{"0.125", "g", "125mg"},
		{"0.5", "kg", "0.5kg"},
		{"0.125", "kg", "125g"},
		{"1.488", "kg", "1488g"},
		{"0.33", "l", "0.33l"},
		{"0.375", "l", "375ml"},
		{"2.5", "ml", "2.5ml"},
		{"2.125", "ml", "2.13ml"},
		{"0.004", "ml", ""},
		{"30.0", "m", "30m"},
		{"1.625", "m", "162.5cm"},
		{"1.488", "m2", "1.49sqm"},
		{"0.004", "m2", ""},
		{"0.005", "m2", ""},
		{"0.015", "m2", ""},
		{"0.505", "m2", "0.51sqm"},
		{"0.5", "m3", "500l"},
		{"1.0", "m3", "1cbm"},
		{"2.5", "m3", "2.5cbm"},
		{"1.234", "m3", "1234l"},
		{"999999.999", "kg", "999999999g"},
		{"30.0", "wash", ""},
		{"30.0", "dose", ""},
		{"0.125", "dose", ""},
		{"6.0", "piece", "6ct"},
	} {
		got, err := googleMeasure(json.Number(tc.quantity), tc.unit)
		require.NoError(t, err, "%s %s", tc.quantity, tc.unit)
		assert.Equal(t, tc.want, got, "%s %s", tc.quantity, tc.unit)
	}
}

// A quantity or an amount that is missing or no number fails the
// generation, like a bad price.
func TestUnitPricingRefusesABadNumber(t *testing.T) {
	for _, tc := range []struct {
		amount, quantity json.Number
		want             string
	}{
		{"1.0", "", "bad quantity"},
		{"", "1.0", "without its amount"},
		{"x", "1.0", "bad amount"},
	} {
		p := fixtureProducts()[0]
		p.PricePerUnit = &django.PricePerUnit{
			Amount: tc.amount, Per: django.UnitLitre,
			Quantity: tc.quantity, Unit: django.UnitLitre,
		}
		_, err := newFeedItem(&p, testFeedContext())
		require.ErrorContains(t, err, tc.want)
	}
}
