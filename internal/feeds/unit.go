package feeds

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/money"
)

// What each feed takes for a product sold by weight, volume, length, area
// or count:
//   - Google: unit_pricing_measure, a number with at most two decimals
//     and a unit (support.google.com/merchants/answer/6324455), and
//     unit_pricing_base_measure, a whole number and a unit
//     (support.google.com/merchants/answer/6324490). Google works the
//     price per unit out itself.
//   - Meta: unit_price, the price of one unit
//     (developers.facebook.com/documentation/ads-commerce/catalog/reference).
//     TikTok, which reads the same document, lists no such field
//     (ads.tiktok.com/help/article/catalog-product-parameters).
//   - ACP: unit_price (testdata/schemas/acp).
//
// The price of one unit is always Django's: the gateway computes none.

// feedUnitCodes are the units Google's two attributes and Meta's
// unit_price both take, by Django's unit. Neither takes a wash or a dose.
var feedUnitCodes = map[string]string{
	django.UnitGram:        "g",
	django.UnitKilogram:    "kg",
	django.UnitMillilitre:  "ml",
	django.UnitLitre:       "l",
	django.UnitMetre:       "m",
	django.UnitSquareMetre: "sqm",
	django.UnitCubicMetre:  "cbm",
	django.UnitPiece:       "ct",
}

// smallerUnits are the smaller units Google takes, and how many of each
// make one of Django's. Its list has none below a millilitre or a square
// metre.
var smallerUnits = map[string]struct {
	code  string
	count int64
}{
	django.UnitGram:       {"mg", 1000},
	django.UnitKilogram:   {"g", 1000},
	django.UnitLitre:      {"ml", 1000},
	django.UnitMetre:      {"cm", 100},
	django.UnitCubicMetre: {"l", 1000},
}

// unitPricing is a feed item's net quantity and price per unit.
type unitPricing struct {
	// Quantity, Unit and Per are as Django writes them.
	Quantity  json.Number
	Unit, Per string
	// AmountMinor is the price of one Per unit, in minor units.
	AmountMinor int64
	// Measure and BaseMeasure are Google's two attributes, both empty
	// where it has no counterpart.
	Measure, BaseMeasure string
}

func newUnitPricing(p *django.PricePerUnit) (*unitPricing, error) {
	if p == nil {
		return nil, nil
	}
	// MinorUnits reads no amount as zero, which would go out as a price.
	if p.Amount == "" {
		return nil, errors.New("feeds: a price per unit without its amount")
	}
	amount, err := money.MinorUnits(p.Amount.String())
	if err != nil {
		return nil, err
	}
	measure, err := googleMeasure(p.Quantity, p.Unit)
	if err != nil {
		return nil, err
	}
	u := &unitPricing{
		Quantity: p.Quantity, Unit: p.Unit, Per: p.Per, AmountMinor: amount,
	}
	if base := feedUnitCodes[p.Per]; base != "" && measure != "" {
		u.Measure, u.BaseMeasure = measure, "1"+base
	}
	return u, nil
}

// googleMeasure is what the pack holds as unit_pricing_measure takes it,
// empty for a unit Google does not know and for a quantity two decimals
// would move by more than one percent (0.005 square metres would read 0.01,
// at half the real price per unit). Google rounds to two decimals, so a quantity with a
// third one goes out in the smaller unit, where there is one, and so does
// a volume under a cubic metre: 18 litres, not 0.018 cbm, which would read
// 0.02.
func googleMeasure(quantity json.Number, unit string) (string, error) {
	q, err := strconv.ParseFloat(quantity.String(), 64)
	if err != nil {
		return "", fmt.Errorf("feeds: bad quantity %q: %w", quantity, err)
	}
	// Django's quantities have three decimals at most.
	thousandths := int64(math.Round(q * 1000))
	code := feedUnitCodes[unit]
	if smaller, ok := smallerUnits[unit]; ok && (thousandths%10 != 0 ||
		unit == django.UnitCubicMetre && thousandths < 1000) {
		code, thousandths = smaller.code, thousandths*smaller.count
	}
	hundredths := (thousandths + 5) / 10
	if code == "" || abs(hundredths*10-thousandths)*100 > thousandths ||
		hundredths <= 0 {
		return "", nil
	}
	return strconv.FormatFloat(float64(hundredths)/100, 'f', -1, 64) + code, nil
}

func abs(n int64) int64 { return max(n, -n) }

// appendUnitPricing adds the document's unit pricing elements. Meta asks
// for a positive amount, and its own elements carry no g: prefix.
func (w *rssWriter) appendUnitPricing(
	fields []string, u *unitPricing, currency string,
) []string {
	if w.google {
		if u.Measure == "" {
			return fields
		}
		return append(fields,
			"<g:unit_pricing_measure>"+u.Measure+"</g:unit_pricing_measure>",
			"<g:unit_pricing_base_measure>"+u.BaseMeasure+
				"</g:unit_pricing_base_measure>")
	}
	code := feedUnitCodes[u.Per]
	if code == "" || u.AmountMinor <= 0 {
		return fields
	}
	return append(fields, fmt.Sprintf(
		"<unit_price><value>%s</value><currency>%s</currency>"+
			"<unit>%s</unit></unit_price>",
		money.Format(u.AmountMinor), escapeXML(currency), code))
}
