package acp

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// A create the store refuses leaves no session, and is the spec's Error
// (upstreamError). An update it refuses leaves the session as it was,
// which the spec has answered with the session: "Use MessageError—not
// Error—when you can return a valid CheckoutSession and the problem is
// conversational (... out of stock → code "out_of_stock")". The session is
// as it was because the store refuses an update before it writes, or takes
// its lines whole; a discount code it refuses is no failure of the update
// but a rejection the session lists. An outage or a throttle is no refusal,
// and an Error on both, and so is a cart that is gone (writeCartGone).

// paramLineItems is a session's, and a request's, list of items.
const paramLineItems = "$.line_items"

// unknownItemError refuses an item whose id cannot be a product's: at is
// its place in the request's line_items.
type unknownItemError struct{ at int }

func (e *unknownItemError) Error() string {
	return fmt.Sprintf("line_items[%d].id names no item of this store", e.at)
}

// msgInvalidQuantity answers checkout.ErrInvalidQuantity.
const msgInvalidQuantity = "Every line item's quantity must be at least " +
	"1, and a product's lines together at most 9007199254740991."

// submittedAt is where a request holds what the store's order body calls by
// the key. ACP offers no pickup point, so it submits none of its members. The
// order's region is none of a request's texts: it is the store's code for the
// one state names (checkout.ResolveRegion).
var submittedAt = map[string]string{
	"firstName":            "$.buyer.first_name",
	"lastName":             "$.buyer.last_name",
	"email":                "$.buyer.email",
	"phone":                "$.buyer.phone_number",
	"street":               paramLineOne,
	"addressLine2":         "$.fulfillment_details.address.line_two",
	"city":                 "$.fulfillment_details.address.city",
	"zipcode":              "$.fulfillment_details.address.postal_code",
	"countryId":            paramCountry,
	"shippingProviderCode": "$.selected_fulfillment_options",
	"codes":                "$.discounts.codes",
}

// checkSubmitted refuses a submission with a text longer than the store
// takes (*django.OverlongError), before anything is looked up or stored for
// it. The session holds what was submitted; discounts are its codes, if any.
// contact says where the buyer's texts were taken from (applyBuyer).
func checkSubmitted(
	s *checkout.Session, contact map[string]string, discounts *DiscountsIn,
) error {
	var err error
	if discounts != nil {
		err = checkout.CheckDiscountCodes(discounts.Codes)
	}
	if err == nil {
		err = s.CheckLengths()
	}
	long, ok := errors.AsType[*django.OverlongError](err)
	if !ok {
		return err
	}
	return &overlongError{long: long, contact: contact}
}

// overlongError is a *django.OverlongError of a submission, which names each
// part where the request holds it.
type overlongError struct {
	long    *django.OverlongError
	contact map[string]string
}

func (e *overlongError) Error() string { return e.long.Error() }
func (e *overlongError) Unwrap() error { return e.long }

// at is where the request holds o.
func (e *overlongError) at(o django.Overlong) string {
	return cmp.Or(e.contact[o.Field], submittedAt[o.Field])
}

// text says every part that is too long.
func (e *overlongError) text() string {
	texts := make([]string, 0, len(e.long.Parts))
	for _, o := range e.long.Parts {
		texts = append(texts, o.Text(e.at(o)))
	}
	return strings.Join(texts, " ")
}

// lineCode is the spec's code for a line the store refused: a MessageError
// takes only the codes its schema lists.
func lineCode(code string) string {
	switch code {
	case django.CodeInsufficientStock:
		return "out_of_stock"
	case django.CodeProductDoesNotExist:
		return "not_found"
	case django.CodeQuantityTooLarge:
		return "quantity_exceeded"
	}
	return "invalid"
}

// limitText is a full cart's refusal: the store's sentence, and what to do.
func limitText(e *django.CartLineLimitError) string {
	return text.Sentence(e.Detail) + " " + checkout.CartLineLimitRemedy(e) +
		"."
}

// writeLinesRefused answers a create whose lines the store refused, naming
// each with its reason. Its code is the lines' own when they share one.
func writeLinesRefused(
	w http.ResponseWriter, refused *django.CartLinesRefusedError,
) {
	code := lineCode(refused.Lines[0].Code)
	texts := make([]string, 0, len(refused.Lines))
	for _, l := range refused.Lines {
		if lineCode(l.Code) != code {
			code = "invalid"
		}
		texts = append(texts, checkout.RefusedLineText(l))
	}
	writeError(w, http.StatusBadRequest, Error{
		Type: "invalid_request", Code: code, Param: paramLineItems,
		Message: strings.Join(texts, " "),
	})
}

// refusalMessages are the error messages of a refused update, and none
// for an error that is no refusal of what it asked.
func refusalMessages(err error) []Message {
	message := func(code, param, content string) Message {
		return Message{Type: "error", Code: code, Param: param,
			Resolution: "recoverable", ContentType: "plain",
			Content: content}
	}
	if refused, ok := errors.AsType[*django.CartLinesRefusedError](err); ok {
		out := make([]Message, 0, len(refused.Lines))
		for _, l := range refused.Lines {
			out = append(out, message(lineCode(l.Code), paramLineItems,
				checkout.RefusedLineText(l)))
		}
		return out
	}
	if limit, ok := errors.AsType[*django.CartLineLimitError](err); ok {
		return []Message{message("maximum_exceeded", paramLineItems,
			limitText(limit))}
	}
	if unknown, ok := errors.AsType[*unknownItemError](err); ok {
		return []Message{message("not_found", paramLineItems,
			unknown.Error()+".")}
	}
	if e, ok := errors.AsType[*overlongError](err); ok {
		out := make([]Message, 0, len(e.long.Parts))
		for _, o := range e.long.Parts {
			at := e.at(o)
			out = append(out, message("invalid", at, o.Text(at)))
		}
		return out
	}
	switch {
	case errors.Is(err, checkout.ErrInvalidQuantity):
		return []Message{message("invalid", paramLineItems,
			msgInvalidQuantity)}
	case errors.Is(err, django.ErrValidation),
		errors.Is(err, django.ErrConflict):
		return []Message{message("invalid", "", rejectedText(err))}
	}
	return nil
}

// rejectedText is the store's own explanation of a refusal, or that it
// gave none.
func rejectedText(err error) string {
	if apiErr, ok := errors.AsType[*django.APIError](err); ok &&
		apiErr.Detail != "" {
		return text.Sentence(apiErr.Detail)
	}
	return "The store rejected the request as invalid."
}

// cartRefusedBy is refusedBy for a call on the session's cart, which the
// store may no longer serve.
func cartRefusedBy(err error) answer {
	if django.CartGone(err) {
		return fromSnapshot(writeCartGone)
	}
	return refusedBy(err)
}

// refusedBy is the answer to an update the store refused with err: the
// session as it is stored, which finish reads, with why. Any other
// failure is upstreamError's.
func refusedBy(err error) answer {
	messages := refusalMessages(err)
	if messages == nil {
		return fromSnapshot(func(w http.ResponseWriter) {
			upstreamError(w, err)
		})
	}
	// The answer is a 200, which its key keeps: noteKept speaks for the
	// 4xx.
	messages[len(messages)-1].Content += checkout.RefusalKept
	return answer{refused: messages}
}
