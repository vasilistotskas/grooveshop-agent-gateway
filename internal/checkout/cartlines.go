package checkout

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// Line is one requested product line.
type Line struct {
	ProductID int64
	Quantity  int
}

// ProductID reads a protocol's item id as the store's product id, and
// reports whether it can be one: the store's ids are positive numbers.
func ProductID(ref string) (int64, bool) {
	id, err := strconv.ParseInt(ref, 10, 64)
	return id, err == nil && id > 0
}

// SyncCartLines makes the Django cart hold exactly lines, or changes
// nothing. UCP has an update replace the checkout, and ACP, which does not
// say, is read the same way: a surface that applied only additions would
// complete an order the buyer no longer wants. A product named on several lines is one cart
// line of their sum (MergeLines).
//
// It is one call, not one a line. A list that takes the place of another
// needs room only for itself, never for both; a refusal in the middle
// cannot leave a cart neither list describes; and it counts once against
// the store's write limit for a cart, whatever its length.
//
// protocol (ProtocolUCP | ProtocolACP) is the surface filling the cart,
// which Django records as the source of a cart that held no lines. A cart
// that held some keeps its source, though none of them stay.
func SyncCartLines(
	ctx context.Context, dj *django.Client, t *tenant.Tenant,
	protocol, cartID string, lines []Line,
) error {
	lines, err := MergeLines(lines)
	if err != nil {
		return err
	}
	list := make([]django.CartLine, 0, len(lines))
	for _, l := range lines {
		list = append(list, django.CartLine{
			Product: l.ProductID, Quantity: l.Quantity,
		})
	}
	return dj.ReplaceCartLines(ctx, t.Domain, t.DefaultLocale, cartID,
		list, agentAttribution(protocol))
}

// CartLineLimitRemedy is what to do about a cart the store lets hold no
// more different products, in the words every surface gives an agent.
func CartLineLimitRemedy(e *django.CartLineLimitError) string {
	return fmt.Sprintf("A cart holds at most %d different products: leave "+
		"one out, or split the purchase into two orders", e.Limit)
}

// RefusedLineText says which product the store refused, why in its own
// words, and what to send instead, in the words both protocols give an
// agent.
func RefusedLineText(l django.RefusedLine) string {
	remedy := "Correct the line, or leave the product out."
	switch l.Code {
	case django.CodeInsufficientStock, django.CodeQuantityTooLarge:
		remedy = "Lower its quantity, or leave the product out."
	case django.CodeProductUnavailable, django.CodeProductDoesNotExist:
		remedy = "Leave the product out."
	}
	return fmt.Sprintf("Product %d: %s %s", l.Product,
		text.Sentence(l.Detail), remedy)
}

// MaxQuantity is the largest quantity a line may ask for, UCP's own
// bound (line_item.json): a sum of two lines within it is exact.
const MaxQuantity = 1<<53 - 1

// ErrInvalidQuantity refuses a line whose quantity is not a count the
// store could take: below 1, or above MaxQuantity once a product's lines
// are summed.
var ErrInvalidQuantity = errors.New(
	"a line item's quantity must be at least 1 and at most 9007199254740991")

// MergeLines folds the lines of one product into one, summing their
// quantities, in the order each product first appears. Django keeps one
// line per product, and refuses a list that names one twice.
//
// A quantity below 1, or a product's sum above MaxQuantity, is
// ErrInvalidQuantity, never folded into another line: the store would
// refuse such a line, and a merge must not turn it into a quantity
// nobody asked for. Each surface calls it where it reads its lines, so a
// refused request writes nothing to the cart.
func MergeLines(lines []Line) ([]Line, error) {
	at := make(map[int64]int, len(lines))
	merged := make([]Line, 0, len(lines))
	for _, l := range lines {
		if l.Quantity < 1 {
			return nil, fmt.Errorf("product %d asks for %d: %w",
				l.ProductID, l.Quantity, ErrInvalidQuantity)
		}
		i, ok := at[l.ProductID]
		if !ok {
			at[l.ProductID] = len(merged)
			merged = append(merged, Line{ProductID: l.ProductID})
			i = len(merged) - 1
		}
		if l.Quantity > MaxQuantity-merged[i].Quantity {
			return nil, fmt.Errorf("product %d's lines add up to more "+
				"than the maximum: %w", l.ProductID, ErrInvalidQuantity)
		}
		merged[i].Quantity += l.Quantity
	}
	return merged, nil
}
