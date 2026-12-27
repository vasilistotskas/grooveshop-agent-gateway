package acp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
)

func refusedLine(id int64, code, detail string) django.RefusedLine {
	return django.RefusedLine{
		Product: id, Quantity: 4,
		Code: code, Detail: detail,
	}
}

var refusedLines = &django.CartLinesRefusedError{Lines: []django.RefusedLine{
	refusedLine(1, django.CodeInsufficientStock, "Not enough stock."),
	refusedLine(8, django.CodeProductUnavailable, "Not available."),
	refusedLine(9, django.CodeProductDoesNotExist, "No such product."),
	refusedLine(10, django.CodeQuantityTooLarge, "Cannot exceed 999."),
}}

var fullCart = &django.CartLineLimitError{Limit: 100, Detail: "Full."}

const fullCartText = "Full. A cart holds at most 100 different products: " +
	"leave one out, or split the purchase into two orders."

// A create the store refuses is the spec's Error, which names every
// refused product with its reason. Its code is the reasons' own when they
// share one.
func TestARefusedCreateIsAnError(t *testing.T) {
	const texts = "Product 1: Not enough stock. Lower its quantity, or " +
		"leave the product out."
	for name, tc := range map[string]struct {
		err  error
		want map[string]any
	}{
		"a full cart": {fullCart, map[string]any{
			"code": "cart_line_limit", "param": "$.line_items",
			"message": fullCartText,
		}},
		"one line": {&django.CartLinesRefusedError{
			Lines: refusedLines.Lines[:1],
		}, map[string]any{
			"code": "out_of_stock", "param": "$.line_items",
			"message": texts,
		}},
		"lines refused for different reasons": {refusedLines, map[string]any{
			"code": "invalid", "param": "$.line_items",
			"message": texts + " Product 8: Not available. Leave the " +
				"product out. Product 9: No such product. Leave the " +
				"product out. Product 10: Cannot exceed 999. Lower its " +
				"quantity, or leave the product out.",
		}},
		"an id that names no item": {&unknownItemError{at: 2}, map[string]any{
			"code": "not_found", "param": "$.line_items[2].id",
			"message": "line_items[2].id names no item of this store.",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			upstreamError(rec, tc.err)
			tc.want["type"] = "invalid_request"
			assert.Equal(t, tc.want, specError(t, rec,
				http.StatusBadRequest, tc.want["code"].(string)))
		})
	}
}

// A refused update answers with the session, so its reasons are the
// session's MessageErrors, whose codes the spec closes. The last says the
// key keeps the answer. What is no refusal has none.
func TestARefusedUpdatesMessagesAreTheSpecs(t *testing.T) {
	schema := compileACP(t, "MessageError")
	for name, tc := range map[string]struct {
		err   error
		codes []string
	}{
		"a full cart": {fullCart, []string{"maximum_exceeded"}},
		"refused lines": {refusedLines, []string{
			"out_of_stock", "invalid", "not_found", "quantity_exceeded"}},
		"an unknown item": {&unknownItemError{at: 0}, []string{"not_found"}},
		"no count":        {checkout.ErrInvalidQuantity, []string{"invalid"}},
		"the store's 400": {&django.APIError{Status: http.StatusBadRequest,
			Detail: "No."}, []string{"invalid"}},
	} {
		t.Run(name, func(t *testing.T) {
			a := refusedBy(tc.err)
			require.Nil(t, a.write)
			var codes []string
			for i, m := range a.refused {
				require.NoError(t, schema.Validate(roundTrip(t, m)))
				codes = append(codes, m.Code)
				assert.Equal(t, "recoverable", m.Resolution)
				last := i == len(a.refused)-1
				assert.Equal(t, last, len(m.Content) > len(checkout.RefusalKept) &&
					m.Content[len(m.Content)-len(checkout.RefusalKept):] ==
						checkout.RefusalKept)
			}
			assert.Equal(t, tc.codes, codes)
		})
	}

	for name, err := range map[string]error{
		"an outage":   django.ErrUpstreamDown,
		"a throttle":  &django.APIError{Status: http.StatusTooManyRequests},
		"a gone cart": django.ErrCartUnreachable,
	} {
		a := refusedBy(err)
		assert.Nil(t, a.refused, name)
		assert.NotNil(t, a.write, name)
	}
}

// A session whose cart the store no longer serves is answered as one that
// is not held, by a write and by a render: an order may exist, and no retry
// reaches the cart again.
func TestAGoneCartIsNotOnlyStartAnother(t *testing.T) {
	gone := []error{
		django.ErrCartUnreachable,
		&django.APIError{Status: http.StatusForbidden},
		&django.APIError{Status: http.StatusNotFound,
			Code: django.CodeCartNotFound},
	}
	h := testHandler(t, unreachableRedis(t))
	s := checkout.NewSession("demostore", "shop.test", checkout.ProtocolACP,
		"29eb4495-e018-45e7-b59c-6646302bd4ef")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, err := range gone {
		for what, write := range map[string]func(http.ResponseWriter){
			"a cart write": cartRefusedBy(err).write,
			"a render": func(w http.ResponseWriter) {
				h.renderFailed(w, req, s, fmt.Errorf("acp: pricing: %w: %w",
					checkout.ErrCartGone, err))
			},
		} {
			rec := httptest.NewRecorder()
			write(rec)
			said := specError(t, rec, http.StatusNotFound, "not_found")
			assert.Equal(t, msgCartGone, said["message"], what)
		}
	}

	// What refuses another read of the render is not the cart.
	for _, err := range []error{django.ErrUpstreamDown, django.ErrForbidden} {
		rec := httptest.NewRecorder()
		h.renderFailed(rec, req, s, err)
		specError(t, rec, http.StatusServiceUnavailable, "unavailable")
	}
	assert.Len(t, cartRefusedBy(fullCart).refused, 1)
}

// An id that is no product's is refused before the store is asked, with
// its place in the request.
func TestCartLinesRefuseAnIDThatIsNoProducts(t *testing.T) {
	for _, id := range []string{"sku", "0", "-3", ""} {
		_, err := cartLines([]ItemRef{{ID: "1"}, {ID: id}})
		assert.Equal(t, &unknownItemError{at: 1}, err, id)
	}
}

// Every text a session holds of its buyer and delivery has a place in ACP's
// requests, which its refusal names. ACP submits no pickup point.
func TestEveryLengthNamesItsMember(t *testing.T) {
	long := strings.Repeat("x", 600)
	s := &checkout.Session{
		Buyer: checkout.Buyer{FirstName: long, LastName: long, Email: long,
			Phone: long},
		Fulfillment: checkout.Fulfillment{ProviderCode: long,
			CountryCode: long, City: long, Zipcode: long, Street: long,
			AddressLine2: long},
	}

	var refused *django.OverlongError
	err := checkSubmitted(s, nil, nil)
	require.ErrorAs(t, err, &refused)

	require.Len(t, refused.Parts, len(submittedAt)-1, "all but the codes")
	for _, m := range refusalMessages(err) {
		assert.Equal(t, "invalid", m.Code)
		assert.NotEmpty(t, m.Param, m.Content)
		assert.True(t, strings.HasPrefix(m.Content, m.Param+" is longer "),
			m.Content)
	}
	assert.Equal(t, "$.discounts.codes lists more than the 10 entries it may "+
		"have.", refusalMessages(checkSubmitted(&checkout.Session{}, nil,
		&DiscountsIn{Codes: make([]string, 11)}))[0].Content)
}

// The white space around a text is no part of it: one as long as the store
// takes is taken with it, and held without it.
func TestTheSpaceAroundATextIsNotItsLength(t *testing.T) {
	text := func(n int) string { return strings.Repeat("ώ", n) }
	spaced := func(n int) string { return "  " + text(n) + " \n" }
	s := &checkout.Session{}
	address := &FulfillmentDetails{Address: &Address{
		LineOne: spaced(255), LineTwo: spaced(255), City: spaced(100),
		PostalCode: spaced(20), Country: " gr ",
	}}

	applyBuyer(s, &Buyer{FirstName: spaced(150), LastName: spaced(150),
		Email: spaced(255), PhoneNumber: spaced(128)}, address)
	applyFulfillment(s, address, nil)

	require.NoError(t, checkSubmitted(s, nil, nil))
	assert.Equal(t, checkout.Buyer{FirstName: text(150), LastName: text(150),
		Email: text(255), Phone: text(128)}, s.Buyer)
	assert.Equal(t, checkout.Fulfillment{Street: text(255),
		AddressLine2: text(255), City: text(100), Zipcode: text(20),
		CountryCode: "GR"}, s.Fulfillment)

	// A name of white space is none: the delivery's contact fills it.
	contact := &checkout.Session{}
	applyBuyer(contact, &Buyer{FirstName: " "}, &FulfillmentDetails{
		Name: " Μαρία  Παπαδοπούλου ", Email: " m@e.test ",
		PhoneNumber: " +30691 "})
	assert.Equal(t, checkout.Buyer{FirstName: "Μαρία",
		LastName: "Παπαδοπούλου", Email: "m@e.test", Phone: "+30691"},
		contact.Buyer)
}

// A contact text taken from fulfillment_details is refused where the request
// holds it, and one sent under buyer at buyer.
func TestAContactTextIsRefusedWhereItWasSent(t *testing.T) {
	long := strings.Repeat("x", 300)
	at := func(b *Buyer, fd *FulfillmentDetails) []string {
		s := &checkout.Session{}
		err := checkSubmitted(s, applyBuyer(s, b, fd), nil)
		var params []string
		for _, m := range refusalMessages(err) {
			assert.True(t, strings.HasPrefix(m.Content, m.Param+" is longer "),
				m.Content)
			params = append(params, m.Param)
		}
		rec := httptest.NewRecorder()
		upstreamError(rec, err)
		body := specError(t, rec, http.StatusBadRequest, "invalid")
		assert.Equal(t, params[0], body["param"])
		return params
	}
	contact := &FulfillmentDetails{Name: long + " " + long, Email: long,
		PhoneNumber: long}

	assert.Equal(t, []string{"$.fulfillment_details.name",
		"$.fulfillment_details.name", "$.fulfillment_details.email",
		"$.fulfillment_details.phone_number"}, at(nil, contact))
	assert.Equal(t, []string{"$.buyer.first_name", "$.buyer.last_name",
		"$.buyer.email", "$.fulfillment_details.phone_number"},
		at(&Buyer{FirstName: long, LastName: long, Email: long}, contact))
}
