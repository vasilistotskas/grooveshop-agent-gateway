package mcpsrv

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/checkout"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/tenant"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/ucp"
)

// UCP answers a refusal with a result. Its MCP binding (Checkout, "Error
// Handling") tells two kinds of failure apart. A business outcome, "errors
// like unavailable merchandise" included, MUST be a result with the UCP
// envelope and messages. A protocol error is what keeps a request from
// being processed: authentication, rate limiting, unavailability.
//
// So each step of the checkout tools fails with an error that says why,
// and what comes of it is decided here, once for all five (refusalOf):
//
//   - an update or a cancel is answered with the checkout as it is stored,
//     the refusal first among its messages (withRefusal), also when another
//     call is at work on it (handlers.busy);
//   - every other refusal, and one whose checkout cannot be rendered, is
//     the spec's error response (refusedResult);
//   - a protocol error stays the tool error it is, with its wait. So does
//     what is refused before the platform is negotiated, whose capabilities
//     an answer declares: a call without its profile or its key.
//
// A refused complete shows no checkout, though one is stored and the spec
// has it returned. That departs from the spec. Showing it would store the
// total it shows (checkout.Session.Shown), and the key of a complete that
// placed nothing is free: a platform that lost the answer and sent the same
// call again would order at a total nobody saw. The checkout can be shown
// once the key keeps its refusal (gateway #336).

// checkoutOp is what the opening steps and the refusals of a checkout tool
// depend on.
type checkoutOp struct {
	// keyed: the call needs an idempotency key.
	keyed bool
	// creates: a call that is refused leaves no checkout.
	creates bool
	// showsRefused: a refusal is answered with the stored checkout.
	showsRefused bool
}

var (
	opCreate   = checkoutOp{creates: true}
	opGet      = checkoutOp{}
	opUpdate   = checkoutOp{showsRefused: true}
	opComplete = checkoutOp{keyed: true}
	opCancel   = checkoutOp{keyed: true, showsRefused: true}
)

// The severities of a refusal's messages (message_error.json).
const (
	severityRecoverable   = "recoverable"
	severityUnrecoverable = "unrecoverable"
)

// codeItemUnavailable is UCP's standard error for an item that cannot be
// purchased.
const codeItemUnavailable = "item_unavailable"

// refusal is why a call was refused, as UCP says it.
type refusal struct {
	// code is the messages' own when they share one, else CodeInvalid.
	code     string
	messages []ucp.Message
}

// refusalOf reads a failed call's error as a refusal, and reports false
// for one that is none: a protocol error, or an error written for no
// agent. shown are the lines of the checkout the answer shows, if any,
// which a message about a line points into.
func refusalOf(
	err error, shown []ucp.LineItem, severity string,
) (refusal, bool) {
	if e, ok := errors.AsType[*django.CartLinesRefusedError](err); ok {
		var r refusal
		for _, l := range e.Lines {
			m := ucp.Message{Type: "error", Code: lineCode(l.Code),
				Severity: severity, Path: linePath(l, shown),
				Text: checkout.RefusedLineText(l)}
			if r.code = m.Code; len(r.messages) > 0 &&
				r.messages[0].Code != m.Code {
				r.code = mcptool.CodeInvalid
			}
			r.messages = append(r.messages, m)
		}
		return r, true
	}
	te, ok := errors.AsType[*mcptool.ToolError](err)
	if !ok {
		return refusal{}, false
	}
	switch te.Code {
	case mcptool.CodeUnavailable, mcptool.CodeThrottled,
		mcptool.CodeUnauthorized:
		return refusal{}, false
	}
	m := ucp.Message{Type: "error", Code: te.Code, Severity: severity,
		Text: refusalText(te)}
	switch te.Code {
	case django.CodeCartLineLimit:
		m.Path = pathLineItems
	case django.CodeLegalDocumentUnavailable, mcptool.CodeCheckoutClosed:
		// The store's to correct, or closed for good: nothing the platform
		// sends changes it. The text says what to do instead.
		m.Severity = severityUnrecoverable
	}
	return refusal{code: te.Code, messages: []ucp.Message{m}}, true
}

// pathLineItems is a checkout's list of lines.
const pathLineItems = "$.line_items"

// lineCode is UCP's code for a line the store refused: its standard error
// where it has one, which platforms answer with an experience of its own,
// else the store's code.
func lineCode(code string) string {
	switch code {
	case django.CodeInsufficientStock:
		return mcptool.CodeOutOfStock
	case django.CodeProductUnavailable, django.CodeProductDoesNotExist:
		return codeItemUnavailable
	}
	return code
}

// linePath points at the refused product's line in the checkout shown, or
// at the list when the checkout does not hold the product: a path is into
// the response, never into the request.
func linePath(l django.RefusedLine, shown []ucp.LineItem) string {
	id := strconv.FormatInt(l.Product, 10)
	at := slices.IndexFunc(shown, func(item ucp.LineItem) bool {
		return item.Item.ID == id
	})
	if at < 0 {
		return pathLineItems
	}
	return fmt.Sprintf("%s[%d]", pathLineItems, at)
}

// refusalText is a ToolError as one text: the store's explanation, what to
// do, and how long to wait first.
func refusalText(te *mcptool.ToolError) string {
	said := te.Hint
	if te.Detail != "" {
		said = text.Sentence(te.Detail) + " " + said
	}
	if te.RetryAfter > 0 {
		said = fmt.Sprintf("%s Wait %d seconds first", text.Sentence(said),
			te.RetryAfter)
	}
	return said
}

// refusedResult answers a refusal that shows no checkout: the spec's error
// response. Its messages are recoverable while a checkout is stored that
// the platform can go on with, and unrecoverable when there is none to act
// on ("retry with new resource or inputs") or it is closed (refusalOf).
func refusedResult(
	op checkoutOp, neg ucp.Negotiated, err error,
) (CheckoutResult, bool) {
	severity := severityRecoverable
	if op.creates || errors.Is(err, errCheckoutGone) ||
		errors.Is(err, errCheckoutCartGone) || errors.Is(err, errIDRequired) {
		severity = severityUnrecoverable
	}
	r, ok := refusalOf(err, nil, severity)
	if !ok {
		return CheckoutResult{}, false
	}
	return CheckoutResult{refusedAs: r.code, failure: ucp.Refused(
		neg.Declaration(ucp.CapabilityCheckout), r.messages)}, true
}

// withRefusal answers a refused update or cancel with the checkout as it
// is stored: the refusal first among its messages, and an open one
// incomplete, which has a platform read them. A checkout that cannot be
// rendered gives err back, for refusedResult.
func (h *handlers) withRefusal(
	ctx context.Context, t *tenant.Tenant, s *checkout.Session,
	neg ucp.Negotiated, err error,
) (*mcp.CallToolResult, CheckoutResult, error) {
	var zero CheckoutResult
	if _, ok := refusalOf(err, nil, severityRecoverable); !ok {
		return nil, zero, err
	}
	_, out, renderErr := h.checkoutResult(ctx, t, s, neg)
	if renderErr != nil {
		return nil, zero, err
	}
	r, _ := refusalOf(err, out.checkout.LineItems, severityRecoverable)
	if errors.As(err, new(*django.CartLinesRefusedError)) {
		// Where a ToolError's hint says it (linesNotSet): at the end.
		r.messages[len(r.messages)-1].Text += " " + checkoutUnchanged
	}
	out.refusedAs = r.code
	out.checkout.Messages = append(
		slices.Clone(r.messages), out.checkout.Messages...)
	if s.Open() {
		out.checkout.Status = string(checkout.StatusIncomplete)
	}
	texts := make([]string, 0, len(r.messages))
	for _, m := range r.messages {
		texts = append(texts, m.Text)
	}
	return textResult("%s", strings.Join(texts, " ")), out, nil
}
