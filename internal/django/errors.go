package django

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// Sentinel errors shared by every protocol surface. Handlers map these to
// MCP tool errors, UCP/ACP error payloads, or HTTP statuses — never raw
// upstream bodies.
var (
	ErrNotFound   = errors.New("django: not found")
	ErrConflict   = errors.New("django: conflict")
	ErrValidation = errors.New("django: invalid request")
	ErrThrottled  = errors.New("django: throttled")
	// ErrUpstreamDown: Django gave no usable answer: a transport failure
	// before the headers or while the body was read, a 5xx or a
	// redirect. A timeout in either phase, the client's own or a context
	// deadline (the gateway's own budget), matches
	// context.DeadlineExceeded as well; a deadline that passes while get
	// waits to retry returns the failure that caused the retry, which
	// does not. A caller that hung up (a cancelled context) is not
	// ErrUpstreamDown: that error wraps context.Canceled only.
	ErrUpstreamDown = errors.New("django: upstream unavailable")
	// ErrUnauthorized: the bearer token is missing, invalid, or expired.
	ErrUnauthorized = errors.New("django: unauthorized")
	// ErrForbidden: the credential is valid but lacks the required scope
	// or permission.
	ErrForbidden = errors.New("django: forbidden")
	// ErrCartUnreachable: Django served another cart than the one named.
	// It never refuses a cart an anonymous caller cannot reach (a
	// signed-in shopper's, or a guest cart since deleted): it serves a
	// new guest cart in its place, and acts on that one.
	ErrCartUnreachable = errors.New("django: cart unreachable")
	// ErrCartTokenRefused: Django refused the signed-in shopper's cart
	// token (unknown, expired or revoked). The cart was not reached, so
	// it is ErrCartUnreachable too.
	ErrCartTokenRefused = fmt.Errorf(
		"django: cart token refused: %w", ErrCartUnreachable)
	// ErrCartHasUnpaidOrder: Django refused an agent's order because an
	// earlier order from the same cart still awaits its online payment
	// (CodeCartHasUnpaidOrder). Nothing was created. The error also
	// carries Django's *APIError, so it is ErrValidation too.
	ErrCartHasUnpaidOrder = errors.New(
		"django: an order from this cart awaits its payment")
	// ErrTotalChanged: Django refused an order because the total the
	// caller expected is not the amount due it computes now
	// (CodeTotalChanged, 409). Nothing was created. The error also
	// carries Django's *APIError, so it is ErrConflict too.
	ErrTotalChanged = errors.New("django: the order total has changed")
	// ErrCartChanged: Django refused an order because the cart is no
	// longer the one the quote the caller expected priced
	// (CodeCartChanged, 409), though its total may be the same. Nothing
	// was created. The error also carries Django's *APIError, so it is
	// ErrConflict too.
	ErrCartChanged = errors.New("django: the cart has changed")
	// ErrLegalDocumentChanged: Django refused an order because a version
	// of the terms of use or the privacy policy it names is no longer the
	// one in force (CodeLegalDocumentChanged, 409): the buyer must be
	// shown the texts again. Nothing was created. The error also carries
	// Django's *APIError, so it is ErrConflict too.
	ErrLegalDocumentChanged = errors.New(
		"django: a legal text shown has changed")
	// ErrLegalDocumentUnavailable: Django refused an order because the
	// store has no text of the terms of use or the privacy policy in the
	// order's language (CodeLegalDocumentUnavailable, 409), a fault of the
	// store that no retry corrects. Nothing was created. When Django said
	// it, the error also carries its *APIError, so it is ErrConflict too.
	ErrLegalDocumentUnavailable = errors.New(
		"django: a legal text is unavailable in the order's language")
)

// APIError is a Django error response (docs/error-contract.md in the
// Django repository). It unwraps to the matching sentinel so callers
// branch with errors.Is.
//
//   - Code: the stable snake_case error code, empty when the body has
//     none (a 5xx from a proxy, a bare list body).
//   - Detail: the store's own explanation, in the request's language: its
//     `detail`, or each field's messages for a validation error. Empty when
//     the body gave neither, so it is always safe to show.
//   - Reason: the machine-readable code some 4xx bodies carry next to
//     detail (coupon, loyalty and gift-card rejections).
//   - Param: the query parameter name some 400 bodies carry next to detail
//     (builder search and review summary refusals).
//   - RetryAfter: the throttle's Retry-After, zero when absent.
//   - Body: the raw (bounded) response, for the few callers that decode a
//     structured failure, such as the stock-shortfall 409.
type APIError struct {
	Status     int
	Code       string
	Detail     string
	Reason     string
	Param      string
	RetryAfter time.Duration
	Body       []byte
}

func (e *APIError) Error() string {
	// A body without detail or fields (a bare list, a proxy page) is
	// still quoted, bounded: an error log needs something to go on.
	detail := e.Detail
	if detail == "" {
		detail = text.Ellipsize(string(e.Body), 512)
	}
	if detail == "" {
		detail = http.StatusText(e.Status)
	}
	if e.Code != "" {
		return fmt.Sprintf("django: status %d (%s): %s",
			e.Status, e.Code, detail)
	}
	return fmt.Sprintf("django: status %d: %s", e.Status, detail)
}

// CouponRejectedError is a coupon apply refused by the store's promotion
// engine: Reason is Django's machine-readable rejection code (the ACP
// discount-extension vocabulary, plus discount_code_not_started), Detail
// the human-readable explanation. It unwraps to ErrValidation so generic
// handlers keep treating it as a 400-class failure.
type CouponRejectedError struct {
	Reason string
	Detail string
}

func (e *CouponRejectedError) Error() string {
	return fmt.Sprintf("django: coupon rejected (%s): %s", e.Reason, e.Detail)
}

func (e *CouponRejectedError) Unwrap() error { return ErrValidation }

// CartLineLimitError refuses a cart more different products than the store
// lets one hold: Limit is how many, Detail the store's own sentence. The
// cart is as it was. It unwraps to ErrValidation.
type CartLineLimitError struct {
	Limit  int
	Detail string
}

func (e *CartLineLimitError) Error() string {
	return fmt.Sprintf("django: a cart holds at most %d products: %s",
		e.Limit, e.Detail)
}

func (e *CartLineLimitError) Unwrap() error { return ErrValidation }

// RefusedLine is a line of a cart's list the store refused: Code says why
// (CodeInsufficientStock and the codes beside it), Detail says it in the
// store's words, in the request's language.
type RefusedLine struct {
	CartLine

	Code   string
	Detail string
}

// CartLinesRefusedError refuses the whole list ReplaceCartLines sent, and
// names every line that was refused, in the list's order. The cart is as
// it was. It unwraps to ErrValidation.
type CartLinesRefusedError struct {
	Lines []RefusedLine
}

func (e *CartLinesRefusedError) Error() string {
	lines := make([]string, 0, len(e.Lines))
	for _, l := range e.Lines {
		lines = append(lines, fmt.Sprintf("product %d (%s): %s",
			l.Product, l.Code, l.Detail))
	}
	return "django: cart lines refused: " + strings.Join(lines, "; ")
}

func (e *CartLinesRefusedError) Unwrap() error { return ErrValidation }

// CartGone reports whether err says that Django no longer serves the cart a
// call on a cart named: it served another (ErrCartUnreachable), answered
// cart_not_found, or refused it (403). An outage is none of these. On a
// call that is not a cart's a 403 means something else.
func CartGone(err error) bool {
	apiErr, _ := errors.AsType[*APIError](err)
	return errors.Is(err, ErrCartUnreachable) ||
		errors.Is(err, ErrForbidden) ||
		(apiErr != nil && errors.Is(err, ErrNotFound) &&
			apiErr.Code == CodeCartNotFound)
}

func (e *APIError) Unwrap() error {
	switch {
	case e.Status == 401:
		return ErrUnauthorized
	case e.Status == 403:
		return ErrForbidden
	case e.Status == 404:
		return ErrNotFound
	case e.Status == 409:
		return ErrConflict
	case e.Status == 429:
		return ErrThrottled
	case e.Status >= 500:
		return ErrUpstreamDown
	case e.Status >= 400:
		return ErrValidation
	}
	return nil
}
